package lib

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/studio-b12/gowebdav"
)

func makeTestDirectory(t *testing.T, m map[string][]byte) string {
	dir := t.TempDir()

	for path, data := range m {
		filename := filepath.Join(dir, path)

		if data == nil {
			err := os.MkdirAll(filename, 0775)
			require.NoError(t, err)
		} else {
			err := os.MkdirAll(filepath.Dir(filename), 0775)
			require.NoError(t, err)

			err = os.WriteFile(filename, data, 0664)
			require.NoError(t, err)
		}
	}

	return dir
}

func makeTestServer(t *testing.T, yamlConfig string) *httptest.Server {
	cfg := writeAndParseConfig(t, yamlConfig, ".yml")
	require.NoError(t, cfg.Validate())

	handler, err := NewHandler(cfg)
	require.NoError(t, err)

	return httptest.NewServer(handler)
}

func TestServerDefaults(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":     []byte("foo"),
		"sub/bar.txt": []byte("bar"),
	})

	srv := makeTestServer(t, "directory: "+dir)
	client := gowebdav.NewClient(srv.URL, "", "")

	// By default, reading permissions.
	files, err := client.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, files, 2)

	data, err := client.Read("/foo.txt")
	require.NoError(t, err)
	require.EqualValues(t, []byte("foo"), data)

	files, err = client.ReadDir("/sub")
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "bar.txt", files[0].Name())

	data, err = client.Read("/sub/bar.txt")
	require.NoError(t, err)
	require.EqualValues(t, []byte("bar"), data)

	// By default, no modification permissions.
	require.ErrorContains(t, client.Mkdir("/dir", 0666), "403")
	require.ErrorContains(t, client.MkdirAll("/dir/path", 0666), "403")
	require.ErrorContains(t, client.Remove("/foo.txt"), "403")
	require.ErrorContains(t, client.RemoveAll("/foo.txt"), "403")
	require.ErrorContains(t, client.Rename("/foo.txt", "/file2.txt", false), "403")
	require.ErrorContains(t, client.Copy("/foo.txt", "/file2.txt", false), "403")
	require.ErrorContains(t, client.Write("/foo.txt", []byte("hello world 2"), 0666), "403")
}

func TestServerCORSConditionalPut(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"a.txt": []byte("a")})

	srv := makeTestServer(t, fmt.Sprintf("directory: %s\ncors:\n  enabled: true\n  allowed_origins: ['https://a.example']", dir))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodOptions, srv.URL+"/a.txt", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://a.example")
	req.Header.Set("Access-Control-Request-Method", "PUT")
	req.Header.Set("Access-Control-Request-Headers", "if-match, if-none-match")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "https://a.example", resp.Header.Get("Access-Control-Allow-Origin"))

	req, err = http.NewRequest(http.MethodGet, srv.URL+"/a.txt", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://a.example")

	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.True(t, strings.EqualFold("ETag", resp.Header.Get("Access-Control-Expose-Headers")))
}

func TestServerCORSPrivateNetwork(t *testing.T) {
	t.Parallel()

	srv := makeTestServer(t, `
cors:
  enabled: true
  allowed_origins: ['*']
  allow_private_network: true`)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodOptions, srv.URL, nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	req.Header.Set("Access-Control-Request-Private-Network", "true")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, "true", resp.Header.Get("Access-Control-Allow-Private-Network"))
}

func TestServerHealth(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{})

	for _, tc := range []struct {
		prefix, method, path string
		status               int
	}{
		{"/", "GET", "/__webdav__/health", http.StatusOK},
		{"/", "HEAD", "/__webdav__/health", http.StatusOK},
		{"/", "PROPFIND", "/__webdav__/health", http.StatusUnauthorized},
		{"/dav", "GET", "/dav/__webdav__/health", http.StatusOK},
		{"/dav", "GET", "/__webdav__/health", http.StatusUnauthorized},
	} {
		t.Run(tc.prefix+" "+tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()

			srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
prefix: %s
users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
`, dir, tc.prefix))
			defer srv.Close()

			req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
			require.NoError(t, err)

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(t, tc.status, resp.StatusCode)
		})
	}
}

func TestServerPartialUpdateOptions(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt": []byte("hello world"),
	})
	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	req, err := http.NewRequest(http.MethodOptions, srv.URL+"/foo.txt", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("DAV"), "sabredav-partialupdate")
	require.Contains(t, resp.Header.Get("Allow"), "PATCH")
	require.Equal(t, partialUpdateContentType, resp.Header.Get("Accept-Patch"))
}

func TestServerPatchPartialUpdate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		initialData string
		body        string
		updateRange string
		wantData    string
	}{{
		name:        "start",
		initialData: "hello world",
		body:        "DAV",
		updateRange: "bytes=6-",
		wantData:    "hello DAVld",
	}, {
		name:        "suffix",
		initialData: "hello world",
		body:        "DAV",
		updateRange: "bytes=-5",
		wantData:    "hello DAVld",
	}, {
		name:        "append",
		initialData: "hello",
		body:        " world",
		updateRange: "append",
		wantData:    "hello world",
	}, {
		name:        "suffix_zero",
		initialData: "hello",
		body:        " world",
		updateRange: "bytes=-0",
		wantData:    "hello world",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{
				"foo.txt": []byte(tc.initialData),
			})
			srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
			defer srv.Close()

			req, err := http.NewRequest("PATCH", srv.URL+"/foo.txt", strings.NewReader(tc.body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", partialUpdateContentType)
			req.Header.Set("X-Update-Range", tc.updateRange)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(t, http.StatusNoContent, resp.StatusCode)
			data, err := os.ReadFile(filepath.Join(dir, "foo.txt"))
			require.NoError(t, err)
			require.Equal(t, tc.wantData, string(data))
		})
	}
}

func TestServerPatchPartialUpdateCreatesSparseFile(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, nil)
	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	req, err := http.NewRequest("PATCH", srv.URL+"/new.bin", strings.NewReader("x"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", partialUpdateContentType)
	req.Header.Set("X-Update-Range", "bytes=3-")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusCreated, resp.StatusCode)
	data, err := os.ReadFile(filepath.Join(dir, "new.bin"))
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 'x'}, data)
}

func TestServerPutContentRangePartialUpdate(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt": []byte("hello world"),
	})
	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPut, srv.URL+"/foo.txt", strings.NewReader("DAV"))
	require.NoError(t, err)
	req.Header.Set("Content-Range", "bytes 6-8/*")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	data, err := os.ReadFile(filepath.Join(dir, "foo.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello DAVld", string(data))
}

func TestServerInterruptedPut(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"foo.txt": []byte("original contents")})
	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	addr := srv.Listener.Addr().(*net.TCPAddr)
	conn, err := net.DialTCP("tcp", nil, addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	_, err = fmt.Fprintf(conn, "PUT /foo.txt HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\npartial", addr)
	require.NoError(t, err)
	require.NoError(t, conn.CloseWrite())

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	data, err := os.ReadFile(filepath.Join(dir, "foo.txt"))
	require.NoError(t, err)
	require.Equal(t, "original contents", string(data))
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestServerPutTargetCreatedElsewhere(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, permissions, header string
		// during creates the target while the body is in flight, rather than before the request.
		during bool
		status int
	}{
		{"If-None-Match before", "CRUD", "If-None-Match: *\r\n", false, http.StatusPreconditionFailed},
		{"If-None-Match during", "CRUD", "If-None-Match: *\r\n", true, http.StatusPreconditionFailed},
		{"create only during", "CR", "", true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{})
			srv := makeTestServer(t, "directory: "+dir+"\npermissions: "+tc.permissions)
			defer srv.Close()

			create := func() {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("theirs"), 0o644))
			}
			if !tc.during {
				create()
			}

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			br := bufio.NewReader(conn)

			// The server answers 100 Continue once the handler reads the body, so
			// a refusal before it spares the client sending the body.
			_, err = fmt.Fprintf(conn, "PUT /a.txt HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\nExpect: 100-continue\r\n%s\r\n", tc.header)
			require.NoError(t, err)
			resp, err := http.ReadResponse(br, nil)
			require.NoError(t, err)

			if tc.during {
				require.Equal(t, http.StatusContinue, resp.StatusCode)
				create()
				_, err = conn.Write([]byte("new"))
				require.NoError(t, err)
				resp, err = http.ReadResponse(br, nil)
				require.NoError(t, err)
			}
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, tc.status, resp.StatusCode)

			data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
			require.NoError(t, err)
			require.Equal(t, "theirs", string(data))
		})
	}
}

func TestServerPutPreconditions(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"a.txt": []byte("old")})

	srv := makeTestServer(t, fmt.Sprintf("directory: %s\npermissions: CRUD", dir))
	defer srv.Close()

	put := func(path string, headers map[string]string) int {
		code, _ := doRequest(t, "PUT", srv.URL+path, "", "", headers, "new")
		return code
	}

	require.Equal(t, http.StatusPreconditionFailed, put("/a.txt", map[string]string{"If-None-Match": "*"}))
	require.Equal(t, http.StatusPreconditionFailed, put("/a.txt", map[string]string{"If-Match": `"stale"`}))
	require.Equal(t, http.StatusPreconditionFailed, put("/b.txt", map[string]string{"If-Match": "*"}))

	data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(data))

	// The ETag a client was handed lets its update through.
	resp, err := http.Head(srv.URL + "/a.txt")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Equal(t, http.StatusCreated, put("/a.txt", map[string]string{"If-Match": resp.Header.Get("ETag")}))
	require.Equal(t, http.StatusCreated, put("/c.txt", map[string]string{"If-None-Match": "*"}))
}

func TestServerPartialUpdateHidesTempPath(t *testing.T) {
	dir := makeTestDirectory(t, map[string][]byte{"a.txt": []byte("a")})

	srv := makeTestServer(t, fmt.Sprintf("directory: %s\npermissions: CRUD", dir))
	defer srv.Close()

	missing := filepath.Join(t.TempDir(), "missing")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, missing)
	}

	code, body := doRequest(t, "PATCH", srv.URL+"/a.txt", "", "", map[string]string{
		"Content-Type":   "application/x-sabredav-partialupdate",
		"X-Update-Range": "bytes=0-0",
	}, "b")
	require.Equal(t, http.StatusMethodNotAllowed, code)
	require.NotContains(t, body, missing)
}

func TestServerPartialUpdateHidesPaths(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{})

	srv := makeTestServer(t, fmt.Sprintf("directory: %s\npermissions: CRUD", dir))
	defer srv.Close()

	code, body := doRequest(t, "PATCH", srv.URL+"/missing/file", "", "", map[string]string{
		"Content-Type":   "application/x-sabredav-partialupdate",
		"X-Update-Range": "append",
	}, "x")
	require.Equal(t, http.StatusConflict, code)
	require.NotContains(t, body, dir)
}

func TestServerPartialUpdateErrors(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		method        string
		body          string
		contentLength int64
		path          string
		headerName    string
		updateRange   string
		contentRange  string
		wantStatus    int
	}{{
		name:          "patch_missing_content_length",
		method:        "PATCH",
		body:          "DAV",
		contentLength: -1,
		updateRange:   "bytes=6-8",
		wantStatus:    http.StatusLengthRequired,
	}, {
		name:        "patch_invalid_range",
		method:      "PATCH",
		body:        "DAV",
		updateRange: "bytes=8-6",
		wantStatus:  http.StatusRequestedRangeNotSatisfiable,
	}, {
		name:        "patch_length_mismatch",
		method:      "PATCH",
		body:        "TOOLONG",
		updateRange: "bytes=6-8",
		wantStatus:  http.StatusRequestedRangeNotSatisfiable,
	}, {
		name:          "put_content_range_length_mismatch",
		method:        http.MethodPut,
		body:          "TOOLONG",
		contentLength: -1,
		contentRange:  "bytes 6-8/*",
		wantStatus:    http.StatusRequestedRangeNotSatisfiable,
	}, {
		name:        "if_none_match",
		method:      "PATCH",
		body:        "DAV",
		headerName:  "If-None-Match",
		updateRange: "bytes=0-2",
		wantStatus:  http.StatusPreconditionFailed,
	}, {
		name:        "if_match",
		method:      "PATCH",
		path:        "/missing.txt",
		body:        "DAV",
		headerName:  "If-Match",
		updateRange: "bytes=0-2",
		wantStatus:  http.StatusPreconditionFailed,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{
				"foo.txt": []byte("hello world"),
			})
			srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
			defer srv.Close()

			var body io.Reader = strings.NewReader(tc.body)
			if tc.contentLength < 0 {
				body = io.NopCloser(strings.NewReader(tc.body))
			}
			path := tc.path
			if path == "" {
				path = "/foo.txt"
			}
			req, err := http.NewRequest(tc.method, srv.URL+path, body)
			require.NoError(t, err)
			if tc.contentLength < 0 {
				req.ContentLength = tc.contentLength
			}
			if tc.method == "PATCH" {
				req.Header.Set("Content-Type", partialUpdateContentType)
				req.Header.Set("X-Update-Range", tc.updateRange)
			}
			if tc.contentRange != "" {
				req.Header.Set("Content-Range", tc.contentRange)
			}
			if tc.headerName != "" {
				req.Header.Set(tc.headerName, "*")
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(t, tc.wantStatus, resp.StatusCode)
			data, err := os.ReadFile(filepath.Join(dir, "foo.txt"))
			require.NoError(t, err)
			require.Equal(t, "hello world", string(data))
		})
	}
}

func TestServerPartialUpdateETagPreconditions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		method       string
		headerName   string
		headerValue  func(string) string
		contentRange string
		wantStatus   int
		wantData     string
	}{{
		name:        "if_match_matches",
		method:      "PATCH",
		headerName:  "If-Match",
		headerValue: func(etag string) string { return etag },
		wantStatus:  http.StatusNoContent,
		wantData:    "hello DAVld",
	}, {
		name:        "if_match_mismatch",
		method:      "PATCH",
		headerName:  "If-Match",
		headerValue: func(string) string { return `"definitely-wrong"` },
		wantStatus:  http.StatusPreconditionFailed,
		wantData:    "hello world",
	}, {
		name:        "if_match_list_matches",
		method:      "PATCH",
		headerName:  "If-Match",
		headerValue: func(etag string) string { return `"definitely-wrong", ` + etag },
		wantStatus:  http.StatusNoContent,
		wantData:    "hello DAVld",
	}, {
		name:        "if_none_match_matches",
		method:      "PATCH",
		headerName:  "If-None-Match",
		headerValue: func(etag string) string { return etag },
		wantStatus:  http.StatusPreconditionFailed,
		wantData:    "hello world",
	}, {
		name:        "if_none_match_mismatch",
		method:      "PATCH",
		headerName:  "If-None-Match",
		headerValue: func(string) string { return `"definitely-wrong"` },
		wantStatus:  http.StatusNoContent,
		wantData:    "hello DAVld",
	}, {
		name:         "put_content_range_if_match_mismatch",
		method:       http.MethodPut,
		headerName:   "If-Match",
		headerValue:  func(string) string { return `"definitely-wrong"` },
		contentRange: "bytes 6-8/*",
		wantStatus:   http.StatusPreconditionFailed,
		wantData:     "hello world",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{
				"foo.txt": []byte("hello world"),
			})
			srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
			defer srv.Close()

			req, err := http.NewRequest(http.MethodHead, srv.URL+"/foo.txt", nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			etag := resp.Header.Get("ETag")
			require.NotEmpty(t, etag)

			req, err = http.NewRequest(tc.method, srv.URL+"/foo.txt", strings.NewReader("DAV"))
			require.NoError(t, err)
			if tc.method == "PATCH" {
				req.Header.Set("Content-Type", partialUpdateContentType)
				req.Header.Set("X-Update-Range", "bytes=6-8")
			}
			if tc.contentRange != "" {
				req.Header.Set("Content-Range", tc.contentRange)
			}
			req.Header.Set(tc.headerName, tc.headerValue(etag))
			resp, err = http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(t, tc.wantStatus, resp.StatusCode)
			data, err := os.ReadFile(filepath.Join(dir, "foo.txt"))
			require.NoError(t, err)
			require.Equal(t, tc.wantData, string(data))
		})
	}
}

func TestServerPartialUpdateHonorsLocks(t *testing.T) {
	t.Parallel()

	const createLockBody = `<?xml version="1.0" encoding="utf-8" ?>
		<D:lockinfo xmlns:D='DAV:'>
			<D:lockscope><D:exclusive/></D:lockscope>
			<D:locktype><D:write/></D:locktype>
			<D:owner>test</D:owner>
		</D:lockinfo>`

	testCases := []struct {
		name     string
		lockPath string
		depth    string
		ifPath   string
	}{{
		name:     "file",
		lockPath: "/foo.txt",
		depth:    "0",
		ifPath:   "/foo.txt",
	}, {
		name:     "root",
		lockPath: "/",
		depth:    "infinity",
		ifPath:   "/",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{
				"foo.txt": []byte("hello world"),
			})
			srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
			defer srv.Close()

			req, err := http.NewRequest("LOCK", srv.URL+tc.lockPath, strings.NewReader(createLockBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/xml")
			req.Header.Set("Depth", tc.depth)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.Copy(io.Discard, resp.Body)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			lockToken := resp.Header.Get("Lock-Token")

			req, err = http.NewRequest("PATCH", srv.URL+"/foo.txt", strings.NewReader("DAV"))
			require.NoError(t, err)
			req.Header.Set("Content-Type", partialUpdateContentType)
			req.Header.Set("X-Update-Range", "bytes=6-8")
			resp, err = http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, 423, resp.StatusCode)

			req, err = http.NewRequest("PATCH", srv.URL+"/foo.txt", strings.NewReader("DAV"))
			require.NoError(t, err)
			req.Header.Set("Content-Type", partialUpdateContentType)
			req.Header.Set("X-Update-Range", "bytes=6-8")
			req.Header.Set("If", fmt.Sprintf("<%s%s> (%s)", srv.URL, tc.ifPath, lockToken))
			resp, err = http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusNoContent, resp.StatusCode)

			data, err := os.ReadFile(filepath.Join(dir, "foo.txt"))
			require.NoError(t, err)
			require.Equal(t, "hello DAVld", string(data))
		})
	}
}

func TestServerHSTS(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]string{
		"false":                           "",
		"true":                            "max-age=31536000",
		`"max-age=60; includeSubDomains"`: "max-age=60; includeSubDomains",
	} {
		handler, err := NewHandler(writeAndParseConfig(t, fmt.Sprintf("directory: %s\nhsts: %s", t.TempDir(), value), ".yml"))
		require.NoError(t, err)

		for _, srv := range []*httptest.Server{httptest.NewServer(handler), httptest.NewTLSServer(handler)} {
			resp, err := srv.Client().Get(srv.URL)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			expected := want
			if srv.TLS == nil {
				expected = ""
			}
			require.Equal(t, expected, resp.Header.Get("Strict-Transport-Security"), value)
			srv.Close()
		}
	}
}

func TestServerSandboxesFiles(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"page.html": []byte("<script>fetch('/')</script>"),
	})
	srv := makeTestServer(t, "directory: "+dir)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/page.html")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "sandbox", resp.Header.Get("Content-Security-Policy"))
}

func TestServerListingCharacters(t *testing.T) {
	t.Parallel()

	contents := map[string][]byte{
		"富/foo.txt": []byte("foo"),
		"你好.txt":    []byte("bar"),
		"foo.txt":   []byte("foo"),
		"🌹.txt":     []byte("foo"),
	}
	expectedNames := []string{"foo.txt", "你好.txt", "富", "🌹.txt"}
	if runtime.GOOS != "windows" {
		// Asterisks are invalid in Windows filenames.
		contents["z*.txt"] = []byte("zbar")
		expectedNames = append(expectedNames, "z*.txt")
	}
	sort.Strings(expectedNames)

	dir := makeTestDirectory(t, contents)

	srv := makeTestServer(t, "directory: "+dir)
	client := gowebdav.NewClient(srv.URL, "", "")

	// By default, reading permissions.
	files, err := client.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, files, len(expectedNames))

	names := make([]string, len(files))
	for i, file := range files {
		names[i] = file.Name()
	}
	sort.Strings(names)

	require.Equal(t, expectedNames, names)

	if runtime.GOOS != "windows" {
		data, err := client.Read("/z*.txt")
		require.NoError(t, err)
		require.EqualValues(t, []byte("zbar"), data)
	}
}

func TestServerAuthentication(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":     []byte("foo"),
		"sub/bar.txt": []byte("bar"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD

users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
`, dir))

	t.Run("Basic Auth", func(t *testing.T) {
		t.Parallel()

		client := gowebdav.NewClient(srv.URL, "basic", "basic")

		files, err := client.ReadDir("/")
		require.NoError(t, err)
		require.Len(t, files, 2)
	})

	t.Run("Unauthorized (No Credentials)", func(t *testing.T) {
		t.Parallel()
		client := gowebdav.NewClient(srv.URL, "", "")
		_, err := client.ReadDir("/")
		require.ErrorContains(t, err, "401")
	})

	t.Run("Unauthorized (Wrong User)", func(t *testing.T) {
		t.Parallel()
		client := gowebdav.NewClient(srv.URL, "wrong", "basic")
		_, err := client.ReadDir("/")
		require.ErrorContains(t, err, "401")
	})

	t.Run("Unauthorized (Wrong Password)", func(t *testing.T) {
		t.Parallel()
		client := gowebdav.NewClient(srv.URL, "basic", "wrong")
		_, err := client.ReadDir("/")
		require.ErrorContains(t, err, "401")
	})
}

func TestServerAuthenticationNoPassword(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":     []byte("foo"),
		"sub/bar.txt": []byte("bar"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
no_password: true
permissions: CRUD

users:
  - username: basic
`, dir))

	t.Run("Basic Auth", func(t *testing.T) {
		t.Parallel()

		client := gowebdav.NewClient(srv.URL, "basic", "")
		files, err := client.ReadDir("/")
		require.NoError(t, err)
		require.Len(t, files, 2)
	})

	t.Run("Unauthorized Wrong User", func(t *testing.T) {
		t.Parallel()
		client := gowebdav.NewClient(srv.URL, "wrong", "")
		_, err := client.ReadDir("/")
		require.ErrorContains(t, err, "401")
	})
}

func TestServerRulesRestrictive(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":   []byte("foo"),
		"bar.js":    []byte("foo js"),
		"a/foo.js":  []byte("foo js"),
		"a/foo.txt": []byte("foo txt"),
		"b/foo.txt": []byte("foo b"),
		"c/a.txt":   []byte("b"),
		"c/b.txt":   []byte("b"),
		"c/c.txt":   []byte("b"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD

users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
    rules:
    - regex: "^.+.js$"
      permissions: R
    - path: "/b/"
      permissions: R
    - path: "/a/foo.txt"
      permissions: none
    - path: "/c/"
      permissions: none
`, dir))

	client := gowebdav.NewClient(srv.URL, "basic", "basic")

	// A rule denying a path also hides it from the collection containing it.
	files, err := client.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, files, 4)
	for _, f := range files {
		require.NotEqual(t, "c", f.Name())
	}

	err = client.Write("/foo.txt", []byte("new"), 0666)
	require.NoError(t, err)

	err = client.Write("/new.txt", []byte("new"), 0666)
	require.NoError(t, err)

	err = client.Copy("/bar.js", "/b/bar.js", false)
	require.ErrorContains(t, err, "403")

	err = client.Copy("/bar.js", "/bar.jsx", false)
	require.NoError(t, err)

	err = client.Copy("/b/foo.txt", "/foo1.txt", false)
	require.NoError(t, err)

	err = client.Rename("/b/foo.txt", "/foo2.txt", false)
	require.ErrorContains(t, err, "403")

	_, err = client.Read("/a/foo.txt")
	require.ErrorContains(t, err, "403")

	err = client.Write("/a/foo.js", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	err = client.Write("/b/foo.txt", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	_, err = client.ReadDir("/c")
	require.ErrorContains(t, err, "403")

	_, err = client.Read("/c/a.txt")
	require.ErrorContains(t, err, "403")

	err = client.Write("/c/b.txt", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	err = client.MkdirAll("/d/foo/bar", 0666)
	require.NoError(t, err)

	err = client.Write("/d/foo/bar/test.txt", []byte("test"), 0666)
	require.NoError(t, err)
}

func TestServerRulesAdditive(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":   []byte("foo"),
		"bar.js":    []byte("foo js"),
		"a/foo.js":  []byte("foo js"),
		"a/foo.txt": []byte("foo txt"),
		"b/foo.txt": []byte("foo b"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: none

users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
    rules:
    - regex: "^.+.js$"
      permissions: R
    - path: "/a/foo.txt"
      permissions: CRU
    - path: "/b/"
      permissions: D
`, dir))

	client := gowebdav.NewClient(srv.URL, "basic", "basic")

	_, err := client.ReadDir("/")
	require.ErrorContains(t, err, "403")

	err = client.Write("/foo.txt", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	err = client.Write("/new.txt", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	err = client.Copy("/bar.js", "/a/foo.txt", true)
	require.NoError(t, err)

	err = client.Remove("/b/foo.txt")
	require.NoError(t, err)
}

func TestServerRulesPrefix(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":   []byte("foo"),
		"bar.js":    []byte("foo js"),
		"a/foo.js":  []byte("foo js"),
		"a/foo.txt": []byte("foo txt"),
		"b/foo.txt": []byte("foo b"),
		"c/a.txt":   []byte("b"),
		"c/b.txt":   []byte("b"),
		"c/c.txt":   []byte("b"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
prefix: /prefix

users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
    rules:
    - regex: "^.+.js$"
      permissions: R
    - path: "/b/"
      permissions: R
    - path: "/a/foo.txt"
      permissions: none
    - path: "/c/"
      permissions: none
`, dir))

	client := gowebdav.NewClient(srv.URL, "basic", "basic")

	// A rule denying a path also hides it from the collection containing it.
	files, err := client.ReadDir("/prefix")
	require.NoError(t, err)
	require.Len(t, files, 4)
	for _, f := range files {
		require.NotEqual(t, "c", f.Name())
	}

	err = client.Write("/prefix/foo.txt", []byte("new"), 0666)
	require.NoError(t, err)

	err = client.Write("/prefix/new.txt", []byte("new"), 0666)
	require.NoError(t, err)

	err = client.Copy("/prefix/bar.js", "/prefix/b/bar.js", false)
	require.ErrorContains(t, err, "403")

	err = client.Copy("/prefix/bar.js", "/prefix/bar.jsx", false)
	require.NoError(t, err)

	err = client.Copy("/prefix/b/foo.txt", "/prefix/foo1.txt", false)
	require.NoError(t, err)

	err = client.Rename("/prefix/b/foo.txt", "/prefix/foo2.txt", false)
	require.ErrorContains(t, err, "403")

	_, err = client.Read("/prefix/a/foo.txt")
	require.ErrorContains(t, err, "403")

	err = client.Write("/prefix/a/foo.js", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	err = client.Write("/prefix/b/foo.txt", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")

	_, err = client.ReadDir("/prefix/c")
	require.ErrorContains(t, err, "403")

	_, err = client.Read("/prefix/c/a.txt")
	require.ErrorContains(t, err, "403")

	err = client.Write("/prefix/c/b.txt", []byte("new"), 0666)
	require.ErrorContains(t, err, "403")
}

func TestServerMultiDirectories(t *testing.T) {
	t.Parallel()

	dirC := makeTestDirectory(t, map[string][]byte{
		"foo.txt":              []byte("foo"),
		"folder/nested.txt":    []byte("nested"),
		"public/access/ok.txt": []byte("ok"),
	})
	dirD := makeTestDirectory(t, map[string][]byte{
		"bar.txt": []byte("bar"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: CRUD
directories:
  - c: %s
  - d: %s
`, dirC, dirD))
	client := gowebdav.NewClient(srv.URL, "", "")

	files, err := client.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.Equal(t, "c", files[0].Name())
	require.Equal(t, "d", files[1].Name())

	data, err := client.Read("/c/foo.txt")
	require.NoError(t, err)
	require.EqualValues(t, []byte("foo"), data)

	data, err = client.Read("/d/bar.txt")
	require.NoError(t, err)
	require.EqualValues(t, []byte("bar"), data)

	err = client.Copy("/c/foo.txt", "/d/copied.txt", false)
	require.NoError(t, err)
	data, err = os.ReadFile(filepath.Join(dirD, "copied.txt"))
	require.NoError(t, err)
	require.EqualValues(t, []byte("foo"), data)

	err = client.Rename("/c/foo.txt", "/d/moved.txt", false)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(dirC, "foo.txt"))
	data, err = os.ReadFile(filepath.Join(dirD, "moved.txt"))
	require.NoError(t, err)
	require.EqualValues(t, []byte("foo"), data)

	err = client.Rename("/d/bar.txt", "/d/renamed.txt", false)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(dirD, "bar.txt"))
	data, err = os.ReadFile(filepath.Join(dirD, "renamed.txt"))
	require.NoError(t, err)
	require.EqualValues(t, []byte("bar"), data)

	err = client.Rename("/c/folder", "/d/folder", false)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(dirC, "folder"))
	data, err = os.ReadFile(filepath.Join(dirD, "folder", "nested.txt"))
	require.NoError(t, err)
	require.EqualValues(t, []byte("nested"), data)

	require.ErrorContains(t, client.Remove("/c"), "405")
	require.Error(t, client.Write("/c", []byte("blocked"), 0666))
	require.ErrorContains(t, client.Rename("/d", "/c/d", false), "403")
}

func TestServerMultiDirectoriesRules(t *testing.T) {
	t.Parallel()

	dirC := makeTestDirectory(t, map[string][]byte{
		"public/access/ok.txt": []byte("ok"),
	})
	dirD := makeTestDirectory(t, map[string][]byte{
		"public/access/no.txt": []byte("no"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: none
directories:
  - c: %s
  - d: %s
rules:
  - path: /c/public/access/
    permissions: R
`, dirC, dirD))
	client := gowebdav.NewClient(srv.URL, "", "")

	data, err := client.Read("/c/public/access/ok.txt")
	require.NoError(t, err)
	require.EqualValues(t, []byte("ok"), data)

	_, err = client.Read("/d/public/access/no.txt")
	require.ErrorContains(t, err, "403")

	_, err = client.Read("/public/access/ok.txt")
	require.ErrorContains(t, err, "403")
}

func TestServerMultiDirectoriesBackslash(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		t.Skip("backslash is a separator only on Windows")
	}

	root := makeTestDirectory(t, map[string][]byte{
		"outside.txt":    []byte("outside"),
		"alpha/mine.txt": []byte("mine"),
		"beta":           nil,
	})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: CRUD
directories:
  - alpha: %s
  - beta: %s
`, filepath.Join(root, "alpha"), filepath.Join(root, "beta")))
	defer srv.Close()

	move := func(source, destination string) int {
		req, err := http.NewRequest("MOVE", srv.URL+source, nil)
		require.NoError(t, err)
		req.Header.Set("Destination", destination)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	// Out of every mount, and into one.
	require.Equal(t, http.StatusBadRequest, move("/alpha/x%5C..%5C..%5Coutside.txt", "/beta/stolen.txt"))
	require.FileExists(t, filepath.Join(root, "outside.txt"))
	require.NoFileExists(t, filepath.Join(root, "beta", "stolen.txt"))

	// Into a mount, and out of every one.
	require.Equal(t, http.StatusBadRequest, move("/alpha/mine.txt", "/beta/x%5C..%5C..%5Cplanted.txt"))
	require.FileExists(t, filepath.Join(root, "alpha", "mine.txt"))
	require.NoFileExists(t, filepath.Join(root, "planted.txt"))
}

func TestServerMultiDirectoriesPrefix(t *testing.T) {
	t.Parallel()

	dirC := makeTestDirectory(t, map[string][]byte{
		"foo.txt": []byte("foo"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: R
prefix: /prefix
directories:
  - c: %s
`, dirC))
	client := gowebdav.NewClient(srv.URL, "", "")

	files, err := client.ReadDir("/prefix")
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "c", files[0].Name())

	data, err := client.Read("/prefix/c/foo.txt")
	require.NoError(t, err)
	require.EqualValues(t, []byte("foo"), data)
}

func TestServerPermissions(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"foo.txt":   []byte("foo"),
		"a/foo.txt": []byte("foo a"),
		"b/foo.txt": []byte("foo b"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CR

users:
  - username: a
    password: '{bcrypt}$2a$04$.YVze4CyAyXukwJekpsmVeMxBrxIWhm05FL0ID0Y1C9M37HjqtUrm'
    directory: %s/a
  - username: b
    password: '{bcrypt}$2a$04$BQ.geyOyIA0vT6vxe9yPduVqBgbU6Ff5xqLvnMdzZ.wOvSWcXGu4u'
    directory: %s/b
    permissions: R
`, dir, dir, dir))

	t.Run("User A", func(t *testing.T) {
		t.Parallel()

		client := gowebdav.NewClient(srv.URL, "a", "a")

		files, err := client.ReadDir("/")
		require.NoError(t, err)
		require.Len(t, files, 1)

		data, err := client.Read("/foo.txt")
		require.NoError(t, err)
		require.EqualValues(t, []byte("foo a"), data)

		err = client.Copy("/foo.txt", "/copy.txt", false)
		require.NoError(t, err)

		err = client.Copy("/foo.txt", "/copy.txt", true)
		require.ErrorContains(t, err, "403")

		err = client.Rename("/foo.txt", "/copy.txt", true)
		require.ErrorContains(t, err, "403")

		data, err = client.Read("/copy.txt")
		require.NoError(t, err)
		require.EqualValues(t, []byte("foo a"), data)
	})

	t.Run("User B", func(t *testing.T) {
		t.Parallel()

		client := gowebdav.NewClient(srv.URL, "b", "b")

		files, err := client.ReadDir("/")
		require.NoError(t, err)
		require.Len(t, files, 1)

		data, err := client.Read("/foo.txt")
		require.NoError(t, err)
		require.EqualValues(t, []byte("foo b"), data)

		err = client.Copy("/foo.txt", "/copy.txt", false)
		require.ErrorContains(t, err, "403")
	})
}

func TestServerRulesDotSegments(t *testing.T) {
	t.Parallel()

	// Sends a request with an unmodified request-target, since a WebDAV client
	// would normalize the dot segments away before they reach the server.
	do := func(t *testing.T, method, url string, header map[string]string) int {
		t.Helper()

		req, err := http.NewRequest(method, url, nil)
		require.NoError(t, err)
		for k, v := range header {
			req.Header.Set(k, v)
		}

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	makeServer := func(t *testing.T) (*httptest.Server, string) {
		dir := makeTestDirectory(t, map[string][]byte{
			"public/pub.txt":  []byte("public"),
			"secret/flag.txt": []byte("secret"),
			"secret/keep.txt": []byte("keep"),
		})

		srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/secret/"
    permissions: none
`, dir))
		t.Cleanup(srv.Close)
		return srv, dir
	}

	t.Run("Source Path", func(t *testing.T) {
		t.Parallel()
		srv, _ := makeServer(t)

		for _, path := range []string{
			"/secret/flag.txt",
			"/public/../secret/flag.txt",
			"/public/%2e%2e/secret/flag.txt",
			"/public/../secret/",
			"/secret/.",
			"/secret/%2e",
		} {
			require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+path, nil), path)
		}

		require.Equal(t, http.StatusForbidden, do(t, "PUT", srv.URL+"/public/%2e%2e/secret/new.txt", nil))
		require.Equal(t, http.StatusForbidden, do(t, "DELETE", srv.URL+"/public/%2e%2e/secret/keep.txt", nil))

		// A request that resolves outside a rule must still succeed.
		require.Equal(t, http.StatusOK, do(t, "GET", srv.URL+"/secret/../public/pub.txt", nil))
	})

	t.Run("Destination Header", func(t *testing.T) {
		t.Parallel()
		srv, _ := makeServer(t)

		for _, destination := range []string{
			srv.URL + "/public/%2e%2e/secret/moved.txt",
			srv.URL + "/public/../secret/moved.txt",
			"/public/%2e%2e/secret/moved.txt",
		} {
			code := do(t, "MOVE", srv.URL+"/public/pub.txt", map[string]string{
				"Destination": destination,
				"Overwrite":   "T",
			})
			require.Equal(t, http.StatusForbidden, code, destination)
		}
	})

	t.Run("Regex Rule", func(t *testing.T) {
		t.Parallel()

		dir := makeTestDirectory(t, map[string][]byte{
			"public/pub.txt":  []byte("public"),
			"secret/flag.txt": []byte("secret"),
		})

		srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - regex: "^/secret/"
    permissions: none
`, dir))
		defer srv.Close()

		require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+"/secret/flag.txt", nil))
		require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+"/public/%2e%2e/secret/flag.txt", nil))
	})

	t.Run("Directory Mounts", func(t *testing.T) {
		t.Parallel()

		alpha := makeTestDirectory(t, map[string][]byte{"a.txt": []byte("a")})
		beta := makeTestDirectory(t, map[string][]byte{"b.txt": []byte("b")})

		srv := makeTestServer(t, fmt.Sprintf(`
permissions: CRUD
directories:
  - name: alpha
    path: %s
  - name: beta
    path: %s
rules:
  - path: "/beta/"
    permissions: none
`, alpha, beta))
		defer srv.Close()

		require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+"/beta/b.txt", nil))
		require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+"/alpha/%2e%2e/beta/b.txt", nil))
		require.Equal(t, http.StatusOK, do(t, "GET", srv.URL+"/alpha/a.txt", nil))
	})

	t.Run("No Users", func(t *testing.T) {
		t.Parallel()
		srv, _ := makeServer(t)

		// Without a users block no authentication runs, so the rule is the only
		// access control there is.
		require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+"/public/%2e%2e/secret/flag.txt", nil))
	})
}

func TestServerRulesWindowsAliases(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		t.Skip("only Windows opens these names as another file")
	}

	do := func(t *testing.T, method, url string, header map[string]string) int {
		t.Helper()

		req, err := http.NewRequest(method, url, nil)
		require.NoError(t, err)
		for k, v := range header {
			req.Header.Set(k, v)
		}

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	dir := makeTestDirectory(t, map[string][]byte{
		"public/pub.txt":    []byte("public"),
		"supersecret/f.txt": []byte("secret"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/supersecret/"
    permissions: none
`, dir))
	defer srv.Close()

	// Each names supersecret or a file in it, which the rule must not miss.
	aliases := []string{
		"/SUPERS~1/f.txt",
		"/supersecret./f.txt",
		"/supersecret%20",
		"/supersecret::$INDEX_ALLOCATION/f.txt",
		"/public%5C..%5Csupersecret/f.txt",
		"/con",
	}

	for _, alias := range aliases {
		for _, method := range []string{"GET", "PUT", "DELETE", "PROPFIND"} {
			require.Equal(t, http.StatusBadRequest, do(t, method, srv.URL+alias, nil), method+" "+alias)
		}

		code := do(t, "MOVE", srv.URL+"/public/pub.txt", map[string]string{
			"Destination": alias,
			"Overwrite":   "T",
		})
		require.Equal(t, http.StatusBadRequest, code, "MOVE to "+alias)
	}

	require.FileExists(t, filepath.Join(dir, "supersecret", "f.txt"))
	require.FileExists(t, filepath.Join(dir, "public", "pub.txt"))
	require.Equal(t, http.StatusForbidden, do(t, "GET", srv.URL+"/supersecret/f.txt", nil))
	require.Equal(t, http.StatusOK, do(t, "GET", srv.URL+"/public/pub.txt", nil))
}

func TestServerRulesBareCollection(t *testing.T) {
	t.Parallel()

	do := func(t *testing.T, method, url string) int {
		t.Helper()

		req, err := http.NewRequest(method, url, nil)
		require.NoError(t, err)
		req.Header.Set("Depth", "1")

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	dir := makeTestDirectory(t, map[string][]byte{
		"c/secret.txt": []byte("secret"),
		"cd/open.txt":  []byte("open"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/c/"
    permissions: none
`, dir))
	defer srv.Close()

	// A rule written "/c/" must also cover the collection named without the
	// trailing slash, otherwise the denied directory can be listed or deleted.
	for _, path := range []string{"/c/", "/c", "/c/secret.txt"} {
		require.Equal(t, http.StatusForbidden, do(t, "PROPFIND", srv.URL+path), path)
		require.Equal(t, http.StatusForbidden, do(t, "DELETE", srv.URL+path), path)
	}

	// A sibling whose name merely starts with the same characters is unaffected.
	require.Equal(t, http.StatusMultiStatus, do(t, "PROPFIND", srv.URL+"/cd"))
	require.Equal(t, http.StatusOK, do(t, "GET", srv.URL+"/cd/open.txt"))

	// A rule governs the collection it names, but must not grant access to it
	// that would not otherwise exist: removing "/pub" acts on the root, which
	// the global permissions still deny.
	grantDir := makeTestDirectory(t, map[string][]byte{"pub/x.txt": []byte("x")})
	grantSrv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: none
rules:
  - path: "/pub/"
    permissions: CRUD
`, grantDir))
	defer grantSrv.Close()

	require.Equal(t, http.StatusNoContent, do(t, "DELETE", grantSrv.URL+"/pub/x.txt"))
	require.Equal(t, http.StatusForbidden, do(t, "DELETE", grantSrv.URL+"/pub"))
	require.Equal(t, http.StatusForbidden, do(t, "PROPFIND", grantSrv.URL+"/pub"))
}

// TestServerRulesRegexTrailingSlash covers a regex anchored at the end of a file
// name being evaded by a trailing slash, which the file system drops.
func TestServerRulesRegexTrailingSlash(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"project/.env":    []byte("secret"),
		"www/index.php":   []byte("old"),
		"stage/shell.php": []byte("new"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - regex: '^/www/.*\.php$'
    permissions: R
  - regex: '\.env$'
    permissions: none
`, dir))
	defer srv.Close()

	for _, path := range []string{"/project/.env", "/project/.env/", "/project/.env/."} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			code, _ := doRequest(t, method, srv.URL+path, "", "", nil, "")
			require.Equal(t, http.StatusForbidden, code, method, path)
		}
	}

	for _, path := range []string{"/www/index.php/", "/www/shell.php/"} {
		code, _ := doRequest(t, "PUT", srv.URL+path, "", "", nil, "written")
		require.Equal(t, http.StatusForbidden, code, path)

		code, _ = doRequest(t, "COPY", srv.URL+"/stage/shell.php", "", "", map[string]string{"Destination": srv.URL + path}, "")
		require.Equal(t, http.StatusForbidden, code, path)
	}

	data, err := os.ReadFile(filepath.Join(dir, "project", ".env"))
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))

	data, err = os.ReadFile(filepath.Join(dir, "www", "index.php"))
	require.NoError(t, err)
	require.Equal(t, "old", string(data))
	require.NoFileExists(t, filepath.Join(dir, "www", "shell.php"))
}

// doRequest sends a raw request, for what gowebdav does not expose directly.
// An empty username sends no credentials.
func doRequest(t *testing.T, method, url, username, password string, headers map[string]string, body string) (int, string) {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)

	if username != "" {
		req.SetBasicAuth(username, password)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	return resp.StatusCode, string(data)
}

const exclusiveWriteLock = `<?xml version="1.0" encoding="utf-8" ?>
<D:lockinfo xmlns:D="DAV:">
  <D:lockscope><D:exclusive/></D:lockscope>
  <D:locktype><D:write/></D:locktype>
  <D:owner>tester</D:owner>
</D:lockinfo>`

// TestServerRulesShadowedCollection covers a broader rule shadowing one that
// names a collection: resolving "/data/secret" through "/data/" would skip the
// deny rule, leaving the collection listable, relocatable and removable.
func TestServerRulesShadowedCollection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		config   string
		username string
	}{
		{
			name: "path rule shadows",
			config: `
permissions: none
rules:
  - path: "/data/"
    permissions: CRUD
  - path: "/data/secret/"
    permissions: none`,
		},
		{
			name: "regex rule shadows",
			config: `
permissions: none
rules:
  - regex: "^/data/"
    permissions: CRUD
  - path: "/data/secret/"
    permissions: none`,
		},
		{
			// The shadowing rule need not sit next to the rule it shadows.
			name:     "appended global rule shadows",
			username: "basic",
			config: `
permissions: none
rules:
  - path: "/data/"
    permissions: CRUD
users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
    rules_behavior: append
    rules:
      - path: "/data/secret/"
        permissions: none`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{
				"data/secret/flag.txt": []byte("secret"),
			})

			srv := makeTestServer(t, fmt.Sprintf("directory: %s\n%s\n", dir, tc.config))
			defer srv.Close()

			do := func(method, path string, headers map[string]string) int {
				t.Helper()
				code, _ := doRequest(t, method, srv.URL+path, tc.username, "basic", headers, "")
				return code
			}

			// Controls: the deny rule holds inside the collection, and for the
			// collection named with its trailing slash.
			require.Equal(t, http.StatusForbidden, do("GET", "/data/secret/flag.txt", nil))
			require.Equal(t, http.StatusForbidden, do("PROPFIND", "/data/secret/", map[string]string{"Depth": "1"}))

			// Named without the trailing slash it is the same collection.
			require.Equal(t, http.StatusForbidden, do("PROPFIND", "/data/secret", map[string]string{"Depth": "1"}))
			require.Equal(t, http.StatusForbidden, do("DELETE", "/data/secret", nil))
			require.Equal(t, http.StatusForbidden, do("MOVE", "/data/secret", map[string]string{"Destination": srv.URL + "/data/exposed"}))
			require.Equal(t, http.StatusForbidden, do("COPY", "/data/secret", map[string]string{"Destination": srv.URL + "/data/copied"}))

			require.FileExists(t, filepath.Join(dir, "data", "secret", "flag.txt"))
			require.NoFileExists(t, filepath.Join(dir, "data", "exposed", "flag.txt"))
			require.NoFileExists(t, filepath.Join(dir, "data", "copied", "flag.txt"))
		})
	}
}

func TestServerNoSniffGet(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"page": []byte("<html><body>hi</body></html>"), "a.css": []byte("a {}")})

	get := func(noSniff bool, name string) http.Header {
		srv := makeTestServer(t, fmt.Sprintf("directory: %s\nno_sniff: %t", dir, noSniff))
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/" + name)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.Header
	}

	require.Equal(t, "text/html; charset=utf-8", get(false, "page").Get("Content-Type"))

	header := get(true, "page")
	require.Equal(t, "application/octet-stream", header.Get("Content-Type"))
	require.Equal(t, "nosniff", header.Get("X-Content-Type-Options"))

	require.Equal(t, "text/css; charset=utf-8", get(true, "a.css").Get("Content-Type"))
}

func TestServerXMLBodyLimit(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"a.txt": []byte("a")})

	srv := makeTestServer(t, fmt.Sprintf("directory: %s\npermissions: CRUD", dir))
	defer srv.Close()

	propfind := func(props int) int {
		body := `<D:propfind xmlns:D="DAV:"><D:prop>` + strings.Repeat("<D:x/>", props) + `</D:prop></D:propfind>`
		code, _ := doRequest(t, "PROPFIND", srv.URL+"/a.txt", "", "", map[string]string{"Depth": "0"}, body)
		return code
	}

	require.Equal(t, http.StatusMultiStatus, propfind(1000))
	require.Equal(t, http.StatusBadRequest, propfind(maxXMLBody/6+1))
}

func TestServerLockTimeoutCapped(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"0.txt": nil, "1.txt": nil, "2.txt": nil, "3.txt": nil, "4.txt": nil, "5.txt": nil})

	srv := makeTestServer(t, fmt.Sprintf("directory: %s\npermissions: CRUD", dir))
	defer srv.Close()

	for i, tc := range []struct{ timeout, want string }{
		{"", "Second-3600"},
		{"Infinite, Second-60", "Second-3600"},
		{"Second-99999", "Second-3600"},
		{"Second-60", "Second-60"},
		{"infinite", "Second-3600"},
		{"second-60", "Second-60"},
	} {
		headers := map[string]string{}
		if tc.timeout != "" {
			headers["Timeout"] = tc.timeout
		}

		code, body := doRequest(t, "LOCK", fmt.Sprintf("%s/%d.txt", srv.URL, i), "", "", headers, exclusiveWriteLock)
		require.Equal(t, http.StatusOK, code, tc.timeout)
		require.Contains(t, body, "<D:timeout>"+tc.want+"</D:timeout>", tc.timeout)
	}
}

func TestServerPropfindFiniteDepth(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"sub/file.txt": []byte("file")})

	srv := makeTestServer(t, "directory: "+dir)
	defer srv.Close()

	for _, headers := range []map[string]string{nil, {"Depth": "infinity"}, {"Depth": "INFINITY"}} {
		code, body := doRequest(t, "PROPFIND", srv.URL+"/sub", "", "", headers, "")
		require.Equal(t, http.StatusForbidden, code, headers)
		require.Contains(t, body, "<D:propfind-finite-depth/>")
	}

	// A file has nothing below it, and finite depths list as before.
	code, _ := doRequest(t, "PROPFIND", srv.URL+"/sub/file.txt", "", "", nil, "")
	require.Equal(t, http.StatusMultiStatus, code)

	code, _ = doRequest(t, "PROPFIND", srv.URL+"/sub", "", "", map[string]string{"Depth": "1"}, "")
	require.Equal(t, http.StatusMultiStatus, code)
}

// TestServerRulesCollectionGrantedByEnclosingRule guards the other direction: a
// rule naming a collection must not lose access an enclosing rule grants.
func TestServerRulesCollectionGrantedByEnclosingRule(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"data/sub/foo.txt": []byte("foo")})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: none
rules:
  - path: "/data/"
    permissions: CRUD
  - path: "/data/sub/"
    permissions: CRUD
`, dir))
	defer srv.Close()

	code, _ := doRequest(t, "PROPFIND", srv.URL+"/data/sub", "", "", map[string]string{"Depth": "1"}, "")
	require.Equal(t, http.StatusMultiStatus, code)
}

// TestServerRulesRecursiveDescendants covers operations acting on a whole
// subtree, which authorizing only the requested path let reach denied
// descendants: reading, enumerating, relocating and destroying them.
func TestServerRulesRecursiveDescendants(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"secret/flag.txt":        []byte("top secret"),
		"secret/public-note.txt": []byte("note"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/secret/flag.txt"
    permissions: none
`, dir))
	defer srv.Close()

	// Control: the rule holds when the request names the denied path.
	code, _ := doRequest(t, "GET", srv.URL+"/secret/flag.txt", "", "", nil, "")
	require.Equal(t, http.StatusForbidden, code)

	// Enumerating the parent must not report the denied descendant.
	code, body := doRequest(t, "PROPFIND", srv.URL+"/secret", "", "", map[string]string{"Depth": "1"}, "")
	require.Equal(t, http.StatusMultiStatus, code)
	require.NotContains(t, body, "flag.txt")
	require.Contains(t, body, "public-note.txt")

	// Copying the parent must leave the denied descendant behind, not carry it
	// to a path no rule covers. The permitted sibling still copies.
	code, _ = doRequest(t, "COPY", srv.URL+"/secret", "", "", map[string]string{"Destination": srv.URL + "/stolen", "Depth": "infinity"}, "")
	require.Equal(t, http.StatusCreated, code)

	code, _ = doRequest(t, "GET", srv.URL+"/stolen/flag.txt", "", "", nil, "")
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doRequest(t, "GET", srv.URL+"/stolen/public-note.txt", "", "", nil, "")
	require.Equal(t, http.StatusOK, code)

	// MOVE and DELETE act on the subtree in one call, so they cannot be partial.
	code, _ = doRequest(t, "MOVE", srv.URL+"/secret", "", "", map[string]string{"Destination": srv.URL + "/moved"}, "")
	require.Equal(t, http.StatusForbidden, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/secret", "", "", nil, "")
	require.Equal(t, http.StatusForbidden, code)

	// So does a LOCK, which would reserve the denied descendant against every
	// other writer. Without a Depth header it defaults to infinity.
	for _, depth := range []string{"", "infinity"} {
		code, _ = doRequest(t, "LOCK", srv.URL+"/secret", "", "", map[string]string{"Depth": depth}, exclusiveWriteLock)
		require.Equal(t, http.StatusForbidden, code, depth)
	}

	code, body = doRequest(t, "LOCK", srv.URL+"/secret", "", "", map[string]string{"Depth": "0"}, exclusiveWriteLock)
	require.Equal(t, http.StatusOK, code)

	// A refresh has no body and no Depth, and keeps the scope the lock has.
	_, token, _ := strings.Cut(body, "<D:locktoken><D:href>")
	token, _, _ = strings.Cut(token, "</D:href>")
	require.NotEmpty(t, token)

	code, _ = doRequest(t, "LOCK", srv.URL+"/secret", "", "", map[string]string{"If": "(<" + token + ">)"}, "")
	require.Equal(t, http.StatusOK, code)

	require.FileExists(t, filepath.Join(dir, "secret", "flag.txt"))
}

// TestServerRulesRecursiveDescendantsMultiDir is the same defect across mounts,
// where copying out of one lands the denied file in another.
func TestServerRulesRecursiveDescendantsMultiDir(t *testing.T) {
	t.Parallel()

	dirA := makeTestDirectory(t, map[string][]byte{"secret/flag.txt": []byte("mount secret")})
	dirB := makeTestDirectory(t, map[string][]byte{"keep.txt": []byte("keep")})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: CRUD
directories:
  - name: alpha
    path: %s
  - name: beta
    path: %s
rules:
  - path: "/alpha/secret/flag.txt"
    permissions: none
`, dirA, dirB))
	defer srv.Close()

	code, _ := doRequest(t, "COPY", srv.URL+"/alpha/secret", "", "", map[string]string{"Destination": srv.URL + "/beta/stolen", "Depth": "infinity"}, "")
	require.Equal(t, http.StatusCreated, code)

	code, _ = doRequest(t, "GET", srv.URL+"/beta/stolen/flag.txt", "", "", nil, "")
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/alpha/secret", "", "", nil, "")
	require.Equal(t, http.StatusForbidden, code)

	code, _ = doRequest(t, "LOCK", srv.URL+"/", "", "", nil, exclusiveWriteLock)
	require.Equal(t, http.StatusForbidden, code)

	require.FileExists(t, filepath.Join(dirA, "secret", "flag.txt"))
}

// TestServerRulesDestinationOverwriteDescendants covers a COPY or MOVE onto an
// existing collection, which replaces it: the server deletes the destination
// with "Depth: infinity" first, reaching descendants that authorizing only the
// destination itself let it destroy.
func TestServerRulesDestinationOverwriteDescendants(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"shared/protected/confidential.txt": []byte("top secret"),
		"empty/.keep":                       []byte(""),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/shared/protected/"
    permissions: R
`, dir))
	defer srv.Close()

	confidential := filepath.Join(dir, "shared", "protected", "confidential.txt")

	// Controls: the rule holds when the request names the denied subtree.
	code, _ := doRequest(t, "DELETE", srv.URL+"/shared/protected/confidential.txt", "", "", nil, "")
	require.Equal(t, http.StatusForbidden, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/shared/", "", "", nil, "")
	require.Equal(t, http.StatusForbidden, code)

	// Overwriting the collection above the rule destroys the denied subtree, so
	// it is refused for the same reason DELETE is.
	code, _ = doRequest(t, "MOVE", srv.URL+"/empty/", "", "", map[string]string{
		"Destination": srv.URL + "/shared/",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusForbidden, code)

	// COPY overwrites unless the header says otherwise, so it needs no Overwrite.
	code, _ = doRequest(t, "COPY", srv.URL+"/empty/", "", "", map[string]string{
		"Destination": srv.URL + "/shared/",
		"Depth":       "infinity",
	}, "")
	require.Equal(t, http.StatusForbidden, code)

	require.FileExists(t, confidential)
}

// TestServerRulesDestinationOverwriteDescendantsMultiDir is the same defect
// across mounts, where the destination collection lives under another mount.
func TestServerRulesDestinationOverwriteDescendantsMultiDir(t *testing.T) {
	t.Parallel()

	dirA := makeTestDirectory(t, map[string][]byte{"shared/protected/flag.txt": []byte("mount secret")})
	dirB := makeTestDirectory(t, map[string][]byte{"empty/.keep": []byte("")})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: CRUD
directories:
  - name: alpha
    path: %s
  - name: beta
    path: %s
rules:
  - path: "/alpha/shared/protected/"
    permissions: R
`, dirA, dirB))
	defer srv.Close()

	code, _ := doRequest(t, "MOVE", srv.URL+"/beta/empty/", "", "", map[string]string{
		"Destination": srv.URL + "/alpha/shared/",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusForbidden, code)

	code, _ = doRequest(t, "COPY", srv.URL+"/beta/empty/", "", "", map[string]string{
		"Destination": srv.URL + "/alpha/shared/",
		"Depth":       "infinity",
	}, "")
	require.Equal(t, http.StatusForbidden, code)

	require.FileExists(t, filepath.Join(dirA, "shared", "protected", "flag.txt"))
}

// TestServerRulesDestinationCreatedDescendants checks COPY and MOVE need Create
// on every path they create under the destination.
func TestServerRulesDestinationCreatedDescendants(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"stage/shell.php": []byte("<?php"),
		"www/index.txt":   []byte("index"),
		"project/a.txt":   []byte("a"),
		"project/.env":    []byte("secret"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - regex: '^/www/.*\.php$'
    permissions: R
  - regex: '\.env$'
    permissions: none
`, dir))
	defer srv.Close()

	// Control: the rule holds when the request names the path.
	code, _ := doRequest(t, "PUT", srv.URL+"/www/shell.php", "", "", nil, "<?php")
	require.Equal(t, http.StatusForbidden, code)

	code, _ = doRequest(t, "COPY", srv.URL+"/stage/", "", "", map[string]string{
		"Destination": srv.URL + "/www/copied/",
	}, "")
	require.Equal(t, http.StatusForbidden, code)
	require.NoDirExists(t, filepath.Join(dir, "www", "copied"))

	code, _ = doRequest(t, "MOVE", srv.URL+"/stage/", "", "", map[string]string{
		"Destination": srv.URL + "/www/moved/",
	}, "")
	require.Equal(t, http.StatusForbidden, code)
	require.NoDirExists(t, filepath.Join(dir, "www", "moved"))
	require.FileExists(t, filepath.Join(dir, "stage", "shell.php"))

	// A COPY leaves unreadable entries behind, so they need no Create either.
	code, _ = doRequest(t, "COPY", srv.URL+"/project/", "", "", map[string]string{
		"Destination": srv.URL + "/project2/",
	}, "")
	require.Equal(t, http.StatusCreated, code)
	require.FileExists(t, filepath.Join(dir, "project2", "a.txt"))
	require.NoFileExists(t, filepath.Join(dir, "project2", ".env"))
}

// TestServerDestinationOverwriteRequiresCreate checks the walk is skipped
// without rules only when the permissions themselves allow creating.
func TestServerDestinationOverwriteRequiresCreate(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"src/a.txt":   []byte("a"),
		"dst/old.txt": []byte("old"),
	})

	srv := makeTestServer(t, "directory: "+dir+"\npermissions: RUD\n")
	defer srv.Close()

	for _, method := range []string{"COPY", "MOVE"} {
		code, _ := doRequest(t, method, srv.URL+"/src/", "", "", map[string]string{
			"Destination": srv.URL + "/dst/",
			"Overwrite":   "T",
		}, "")
		require.Equal(t, http.StatusForbidden, code, method)
	}

	require.FileExists(t, filepath.Join(dir, "dst", "old.txt"))
	require.NoFileExists(t, filepath.Join(dir, "dst", "a.txt"))
}

// TestServerRulesDestinationCreatedThroughLinks checks COPY is authorized for
// what it copies through a linked directory, as it follows the link.
func TestServerRulesDestinationCreatedThroughLinks(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"www/index.txt": []byte("index"),
		"stage/a.txt":   []byte("a"),
		"loop/a.txt":    []byte("a"),
	})
	lib := makeTestDirectory(t, map[string][]byte{"shell.php": []byte("<?php")})
	if err := os.Symlink(lib, filepath.Join(dir, "stage", "lib")); err != nil {
		t.Skipf("symbolic links are unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(".", filepath.Join(dir, "loop", "self")))

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - regex: '^/www/.*\.php$'
    permissions: R
`, dir))
	defer srv.Close()

	code, _ := doRequest(t, "COPY", srv.URL+"/stage/", "", "", map[string]string{
		"Destination": srv.URL + "/www/new/",
	}, "")
	require.Equal(t, http.StatusForbidden, code)
	require.NoDirExists(t, filepath.Join(dir, "www", "new"))

	// A link loop ends the walk with an error instead of recursing forever.
	code, _ = doRequest(t, "COPY", srv.URL+"/loop/", "", "", map[string]string{
		"Destination": srv.URL + "/www/loop/",
	}, "")
	require.Equal(t, http.StatusForbidden, code)
}

// TestServerRulesDestinationOverwriteRequiresDelete covers the permission class
// the overwrite is authorized under. Removing a collection is delete-class, so a
// rule that grants writes but withholds D refuses the overwrite, whether it
// governs the destination itself or something beneath it.
func TestServerRulesDestinationOverwriteRequiresDelete(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"empty/.keep":       []byte(""),
		"empty2/.keep":      []byte(""),
		"nodelete/note.txt": []byte("kept by the rule on the collection"),
		"shared/keep/n.txt": []byte("kept by the rule on a descendant"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/nodelete/"
    permissions: CRU
  - path: "/shared/keep/"
    permissions: CRU
`, dir))
	defer srv.Close()

	// The rule governs the destination collection itself.
	code, _ := doRequest(t, "MOVE", srv.URL+"/empty/", "", "", map[string]string{
		"Destination": srv.URL + "/nodelete/",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusForbidden, code)
	require.FileExists(t, filepath.Join(dir, "nodelete", "note.txt"))

	// The rule governs a descendant of the destination collection.
	code, _ = doRequest(t, "MOVE", srv.URL+"/empty2/", "", "", map[string]string{
		"Destination": srv.URL + "/shared/",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusForbidden, code)
	require.FileExists(t, filepath.Join(dir, "shared", "keep", "n.txt"))
}

// TestServerDestinationOverwriteAllowed pins what overwriting a destination is
// still allowed to do, so the delete-class check on collections does not spread
// to writing over a file. Replacing a file is update-class, the same class PUT
// over an existing file needs, which clients rely on when they save by writing a
// temporary file and moving it over the target.
func TestServerDestinationOverwriteAllowed(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"empty/.keep":       []byte(""),
		"empty2/.keep":      []byte(""),
		"plain/note.txt":    []byte("plain"),
		"updatable/doc.txt": []byte("updatable"),
		"source.txt":        []byte("source"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - path: "/updatable/doc.txt"
    permissions: RU
`, dir))
	defer srv.Close()

	// No rule withholds D anywhere under the destination.
	code, _ := doRequest(t, "MOVE", srv.URL+"/empty/", "", "", map[string]string{
		"Destination": srv.URL + "/plain/",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusNoContent, code)

	// A destination that does not exist is created, not overwritten.
	code, _ = doRequest(t, "MOVE", srv.URL+"/empty2/", "", "", map[string]string{
		"Destination": srv.URL + "/fresh/",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusCreated, code)

	// A file destination needs only the U its rule grants, not D.
	code, _ = doRequest(t, "MOVE", srv.URL+"/source.txt", "", "", map[string]string{
		"Destination": srv.URL + "/updatable/doc.txt",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusNoContent, code)
}

// TestServerLockRequiresWritePermission covers LOCK being authorized by any
// permission at all, which let a read-only user create a file by locking a
// missing path, and hold a write lock that blocks legitimate writers.
func TestServerLockRequiresWritePermission(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"existing.txt": []byte("x")})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: none
users:
  - username: reader
    password: '{bcrypt}$2a$04$qeAJ91L.A.Z.w98rmeIvmenXerRkXdAcJFfnoM85mjGnbajK8sDUm'
    permissions: R
  - username: writer
    password: '{bcrypt}$2a$04$XjPtun9EzAuqQV78EZu3NudWUUEO/l.VD94msbNAwZlC54.YEI4lm'
    permissions: CRUD
`, dir))
	defer srv.Close()

	lock := func(username, path string) int {
		t.Helper()
		code, _ := doRequest(t, "LOCK", srv.URL+path, username, username,
			map[string]string{"Timeout": "Infinite", "Content-Type": "application/xml"}, exclusiveWriteLock)
		return code
	}

	// A read-only user may neither lock a resource into existence nor reserve one.
	require.Equal(t, http.StatusForbidden, lock("reader", "/created-by-lock.txt"))
	require.NoFileExists(t, filepath.Join(dir, "created-by-lock.txt"))
	require.Equal(t, http.StatusForbidden, lock("reader", "/existing.txt"))

	// Reading is unaffected.
	code, _ := doRequest(t, "GET", srv.URL+"/existing.txt", "reader", "reader", nil, "")
	require.Equal(t, http.StatusOK, code)

	// A user who can write still locks as before.
	require.Equal(t, http.StatusOK, lock("writer", "/existing.txt"))
	require.Equal(t, http.StatusCreated, lock("writer", "/new.txt"))
}

// TestServerLockTokenMustCoverPath checks a token cannot unlock or refresh a
// lock outside the request path, which tokens being sequential makes easy.
func TestServerLockTokenMustCoverPath(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"a/doc.txt": []byte("alice"),
		"b/x.txt":   []byte("bob"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: none
users:
  - username: alice
    password: '{bcrypt}$2a$04$fFj3eM3V9dDE/2R7.Luc9OMDuO0YCjS6VtKxVujY21MwGJ3UMhss2'
    rules:
      - path: /a/
        permissions: CRUD
  - username: bob
    password: '{bcrypt}$2a$04$LH8Pc1ZiUB9Uw6SrCGlwROE1YjuXnug4CLvfuCkejfLGtrhDNo8K.'
    rules:
      - path: /b/
        permissions: CRUD
`, dir))
	defer srv.Close()

	lock := func(username, path string) string {
		t.Helper()
		req, err := http.NewRequest("LOCK", srv.URL+path, strings.NewReader(exclusiveWriteLock))
		require.NoError(t, err)
		req.SetBasicAuth(username, username)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return strings.Trim(resp.Header.Get("Lock-Token"), "<>")
	}

	alice := lock("alice", "/a/doc.txt")
	require.NotEqual(t, alice, lock("bob", "/b/x.txt"))

	code, _ := doRequest(t, "UNLOCK", srv.URL+"/b/x.txt", "bob", "bob", map[string]string{"Lock-Token": "<" + alice + ">"}, "")
	require.Equal(t, http.StatusConflict, code)

	code, _ = doRequest(t, "LOCK", srv.URL+"/b/x.txt", "bob", "bob", map[string]string{"If": "(<" + alice + ">)"}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/a/doc.txt", "alice", "alice", nil, "overwritten")
	require.Equal(t, http.StatusLocked, code)

	code, _ = doRequest(t, "UNLOCK", srv.URL+"/a/doc.txt", "alice", "alice", map[string]string{"Lock-Token": "<" + alice + ">"}, "")
	require.Equal(t, http.StatusNoContent, code)
}

func TestServerFolderOperationsRespectDescendantLocks(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"d/f.txt":   []byte("locked"),
		"src/a.txt": []byte("source"),
	})

	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	lock := func(path, depth string) string {
		t.Helper()
		headers := map[string]string{"Content-Type": "application/xml"}
		if depth != "" {
			headers["Depth"] = depth
		}
		code, body := doRequest(t, "LOCK", srv.URL+path, "", "", headers, exclusiveWriteLock)
		require.Equal(t, http.StatusOK, code)
		_, token, _ := strings.Cut(body, "<D:locktoken><D:href>")
		token, _, _ = strings.Cut(token, "</D:href>")
		require.NotEmpty(t, token)
		return token
	}

	childToken := lock("/d/f.txt", "0")

	// DELETE and MOVE on the parent folder conflict with the child lock.
	code, _ := doRequest(t, "DELETE", srv.URL+"/d", "", "", nil, "")
	require.Equal(t, http.StatusLocked, code)
	require.FileExists(t, filepath.Join(dir, "d", "f.txt"))

	code, _ = doRequest(t, "MOVE", srv.URL+"/d", "", "", map[string]string{
		"Destination": srv.URL + "/moved",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusLocked, code)
	require.FileExists(t, filepath.Join(dir, "d", "f.txt"))

	// Overwriting a collection with a locked descendant via MOVE or COPY also conflicts.
	code, _ = doRequest(t, "MOVE", srv.URL+"/src", "", "", map[string]string{
		"Destination": srv.URL + "/d",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusLocked, code)
	require.FileExists(t, filepath.Join(dir, "d", "f.txt"))

	code, _ = doRequest(t, "COPY", srv.URL+"/src", "", "", map[string]string{
		"Destination": srv.URL + "/d",
		"Overwrite":   "T",
	}, "")
	require.Equal(t, http.StatusLocked, code)
	require.FileExists(t, filepath.Join(dir, "d", "f.txt"))

	// Copying FROM a folder with a locked descendant to a fresh destination still works.
	code, _ = doRequest(t, "COPY", srv.URL+"/d", "", "", map[string]string{
		"Destination": srv.URL + "/copied",
	}, "")
	require.Equal(t, http.StatusCreated, code)

	// Overwrite: F does not delete the destination collection, so upstream reports 412.
	code, _ = doRequest(t, "COPY", srv.URL+"/src", "", "", map[string]string{
		"Destination": srv.URL + "/d",
		"Overwrite":   "F",
	}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)
	require.FileExists(t, filepath.Join(dir, "d", "f.txt"))

	// A Depth: 0 lock on the folder does not authorize deleting a locked descendant.
	dirToken := lock("/d", "0")
	code, _ = doRequest(t, "DELETE", srv.URL+"/d", "", "", map[string]string{
		"If": "(<" + dirToken + ">)",
	}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)
	require.FileExists(t, filepath.Join(dir, "d", "f.txt"))

	// Once the descendant lock is released, DELETE with the folder lock succeeds.
	code, _ = doRequest(t, "UNLOCK", srv.URL+"/d/f.txt", "", "", map[string]string{
		"Lock-Token": "<" + childToken + ">",
	}, "")
	require.Equal(t, http.StatusNoContent, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/d", "", "", map[string]string{
		"If": "(<" + dirToken + ">)",
	}, "")
	require.Equal(t, http.StatusNoContent, code)
	require.NoDirExists(t, filepath.Join(dir, "d"))

	// Moving a folder with its own Depth: infinity lock token succeeds.
	srcToken := lock("/src", "infinity")
	code, _ = doRequest(t, "MOVE", srv.URL+"/src", "", "", map[string]string{
		"Destination": srv.URL + "/src-moved",
		"If":          "(<" + srcToken + ">)",
	}, "")
	require.Equal(t, http.StatusCreated, code)
	require.FileExists(t, filepath.Join(dir, "src-moved", "a.txt"))
}

// TestServerIfTokensAcrossLists covers clients that send each token in its own
// tagged list, which RFC 4918, section 10.4.1, counts as submitting them all.
func TestServerIfTokensAcrossLists(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"d/a.txt": []byte("a"),
		"d/b.txt": []byte("b"),
		"src.txt": []byte("src"),
		"dst.txt": []byte("dst"),
	})

	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	// Returns a tagged list submitting the token of a new lock on path.
	lock := func(path string) string {
		t.Helper()
		code, body := doRequest(t, "LOCK", srv.URL+path, "", "", map[string]string{
			"Depth":        "0",
			"Content-Type": "application/xml",
		}, exclusiveWriteLock)
		require.Equal(t, http.StatusOK, code)
		_, token, _ := strings.Cut(body, "<D:locktoken><D:href>")
		token, _, _ = strings.Cut(token, "</D:href>")
		require.NotEmpty(t, token)
		return fmt.Sprintf("<%s%s> (<%s>) ", srv.URL, path, token)
	}

	code, _ := doRequest(t, "MOVE", srv.URL+"/src.txt", "", "", map[string]string{
		"Destination": srv.URL + "/dst.txt",
		"Overwrite":   "T",
		"If":          lock("/src.txt") + lock("/dst.txt"),
	}, "")
	require.Equal(t, http.StatusNoContent, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/d", "", "", map[string]string{
		"If": lock("/d/a.txt") + lock("/d/b.txt"),
	}, "")
	require.Equal(t, http.StatusNoContent, code)
	require.NoDirExists(t, filepath.Join(dir, "d"))
}

func TestServerIfHeaderTagMustCoverTarget(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"a.txt":        []byte("hello world"),
		"b.txt":        []byte("other"),
		"unlocked.txt": []byte("free"),
	})

	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	lock := func(path string) string {
		t.Helper()
		code, body := doRequest(t, "LOCK", srv.URL+path, "", "", map[string]string{
			"Depth":        "0",
			"Content-Type": "application/xml",
		}, exclusiveWriteLock)
		require.Equal(t, http.StatusOK, code)
		_, token, _ := strings.Cut(body, "<D:locktoken><D:href>")
		token, _, _ = strings.Cut(token, "</D:href>")
		require.NotEmpty(t, token)
		return token
	}

	aToken := lock("/a.txt")
	bToken := lock("/b.txt")
	otherTagIf := fmt.Sprintf("<%s/b.txt> (<%s>)", srv.URL, bToken)
	ownTagIf := fmt.Sprintf("<%s/a.txt> (<%s>)", srv.URL, aToken)

	// PUT, DELETE, PATCH, partial PUT, and MOVE on locked /a.txt must not pass with /b.txt's tag.
	code, _ := doRequest(t, "PUT", srv.URL+"/a.txt", "", "", map[string]string{"If": otherTagIf}, "hijacked")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/a.txt", "", "", map[string]string{"If": otherTagIf}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "PATCH", srv.URL+"/a.txt", "", "", map[string]string{
		"Content-Type":   partialUpdateContentType,
		"X-Update-Range": "bytes=6-8",
		"If":             otherTagIf,
	}, "BAD")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/a.txt", "", "", map[string]string{
		"Content-Range": "bytes 6-8/*",
		"If":            otherTagIf,
	}, "BAD")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "MOVE", srv.URL+"/a.txt", "", "", map[string]string{
		"Destination": srv.URL + "/moved.txt",
		"If":          otherTagIf,
	}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)

	// A negated condition must not bypass a lock either.
	code, _ = doRequest(t, "PUT", srv.URL+"/a.txt", "", "", map[string]string{
		"If": fmt.Sprintf("(Not <%s>)", aToken),
	}, "hijacked")
	require.Equal(t, http.StatusPreconditionFailed, code)

	data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello world", string(data))

	// A tagged If header for /b.txt still works on an unlocked target, and fails with a wrong token.
	code, _ = doRequest(t, "PUT", srv.URL+"/unlocked.txt", "", "", map[string]string{"If": otherTagIf}, "ok")
	require.Equal(t, http.StatusCreated, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/unlocked.txt", "", "", map[string]string{
		"If": fmt.Sprintf("<%s/b.txt> (<%s>)", srv.URL, aToken),
	}, "bad")
	require.Equal(t, http.StatusPreconditionFailed, code)

	// Tagging the unlocked root must not bypass locks on a child (PATCH, PUT, COPY)
	// nor succeed with a bogus token on an unlocked file.
	rootTagWithAToken := fmt.Sprintf("<%s/> (<%s>)", srv.URL, aToken)
	code, _ = doRequest(t, "PATCH", srv.URL+"/a.txt", "", "", map[string]string{
		"Content-Type":   partialUpdateContentType,
		"X-Update-Range": "bytes=6-8",
		"If":             rootTagWithAToken,
	}, "BAD")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/a.txt", "", "", map[string]string{"If": rootTagWithAToken}, "hijacked")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "COPY", srv.URL+"/unlocked.txt", "", "", map[string]string{
		"Destination": srv.URL + "/a.txt",
		"Overwrite":   "T",
		"If":          rootTagWithAToken,
	}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/unlocked.txt", "", "", map[string]string{
		"If": fmt.Sprintf("<%s/> (<bogus>)", srv.URL),
	}, "bad")
	require.Equal(t, http.StatusPreconditionFailed, code)

	// Using /a.txt's own tagged token succeeds for PATCH and PUT.
	code, _ = doRequest(t, "PATCH", srv.URL+"/a.txt", "", "", map[string]string{
		"Content-Type":   partialUpdateContentType,
		"X-Update-Range": "bytes=6-8",
		"If":             ownTagIf,
	}, "DAV")
	require.Equal(t, http.StatusNoContent, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/a.txt", "", "", map[string]string{"If": ownTagIf}, "updated")
	require.Equal(t, http.StatusCreated, code)
}

func TestServerLockTokenOwnership(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"shared.txt": []byte("hello world"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: none
users:
  - username: alice
    password: '{bcrypt}$2a$04$fFj3eM3V9dDE/2R7.Luc9OMDuO0YCjS6VtKxVujY21MwGJ3UMhss2'
    permissions: CRUD
  - username: bob
    password: '{bcrypt}$2a$04$LH8Pc1ZiUB9Uw6SrCGlwROE1YjuXnug4CLvfuCkejfLGtrhDNo8K.'
    permissions: CRUD
`, dir))
	defer srv.Close()

	code, body := doRequest(t, "LOCK", srv.URL+"/shared.txt", "alice", "alice", map[string]string{
		"Depth":        "0",
		"Content-Type": "application/xml",
	}, exclusiveWriteLock)
	require.Equal(t, http.StatusOK, code)
	_, aliceToken, _ := strings.Cut(body, "<D:locktoken><D:href>")
	aliceToken, _, _ = strings.Cut(aliceToken, "</D:href>")
	require.NotEmpty(t, aliceToken)

	// Bob cannot unlock, refresh, or write through Alice's lock token, even negated.
	code, _ = doRequest(t, "UNLOCK", srv.URL+"/shared.txt", "bob", "bob", map[string]string{
		"Lock-Token": "<" + aliceToken + ">",
	}, "")
	require.Equal(t, http.StatusConflict, code)

	code, _ = doRequest(t, "LOCK", srv.URL+"/shared.txt", "bob", "bob", map[string]string{
		"If": "(<" + aliceToken + ">)",
	}, "")
	require.Equal(t, http.StatusPreconditionFailed, code)

	for _, ifHeader := range []string{
		"(<" + aliceToken + ">)",
		fmt.Sprintf("<%s/shared.txt> (<%s>)", srv.URL, aliceToken),
		"(Not <" + aliceToken + ">)",
	} {
		code, _ = doRequest(t, "PUT", srv.URL+"/shared.txt", "bob", "bob", map[string]string{"If": ifHeader}, "bob")
		require.Equal(t, http.StatusPreconditionFailed, code, ifHeader)

		code, _ = doRequest(t, "DELETE", srv.URL+"/shared.txt", "bob", "bob", map[string]string{"If": ifHeader}, "")
		require.Equal(t, http.StatusPreconditionFailed, code, ifHeader)

		code, _ = doRequest(t, "PATCH", srv.URL+"/shared.txt", "bob", "bob", map[string]string{
			"Content-Type":   partialUpdateContentType,
			"X-Update-Range": "bytes=6-8",
			"If":             ifHeader,
		}, "BOB")
		require.Equal(t, http.StatusPreconditionFailed, code, ifHeader)

		code, _ = doRequest(t, "MOVE", srv.URL+"/shared.txt", "bob", "bob", map[string]string{
			"Destination": srv.URL + "/stolen.txt",
			"If":          ifHeader,
		}, "")
		require.Equal(t, http.StatusPreconditionFailed, code, ifHeader)
	}

	data, err := os.ReadFile(filepath.Join(dir, "shared.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello world", string(data))

	// Alice can still write through, refresh, and unlock her own lock.
	code, _ = doRequest(t, "PUT", srv.URL+"/shared.txt", "alice", "alice", map[string]string{
		"If": "(<" + aliceToken + ">)",
	}, "alice")
	require.Equal(t, http.StatusCreated, code)

	code, _ = doRequest(t, "LOCK", srv.URL+"/shared.txt", "alice", "alice", map[string]string{
		"If": "(<" + aliceToken + ">)",
	}, "")
	require.Equal(t, http.StatusOK, code)

	code, _ = doRequest(t, "UNLOCK", srv.URL+"/shared.txt", "alice", "alice", map[string]string{
		"Lock-Token": "<" + aliceToken + ">",
	}, "")
	require.Equal(t, http.StatusNoContent, code)
}

// TestServerLockNamesStayInsideDirectory covers lock names built from the path
// as sent: dot segments locked a path above the user's directory, covering
// other users, while the file written through them went unchecked.
func TestServerLockNamesStayInsideDirectory(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"alice/note.txt": []byte("alice"),
		"bob/report.txt": []byte("bob"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: none
users:
  - username: alice
    password: '{bcrypt}$2a$04$fFj3eM3V9dDE/2R7.Luc9OMDuO0YCjS6VtKxVujY21MwGJ3UMhss2'
    directory: %s
    permissions: CRUD
  - username: bob
    password: '{bcrypt}$2a$04$LH8Pc1ZiUB9Uw6SrCGlwROE1YjuXnug4CLvfuCkejfLGtrhDNo8K.'
    directory: %s
    permissions: CRUD
`, filepath.Join(dir, "alice"), filepath.Join(dir, "bob")))
	defer srv.Close()

	do := func(username, method, path string, headers map[string]string, body string) int {
		t.Helper()
		code, _ := doRequest(t, method, srv.URL+path, username, username, headers, body)
		return code
	}

	// This locks alice's own root, so bob is not locked out of his.
	require.Equal(t, http.StatusOK, do("alice", "LOCK", "/x/../../..", map[string]string{"Timeout": "Infinite"}, exclusiveWriteLock))
	require.Equal(t, http.StatusCreated, do("bob", "PUT", "/new.txt", nil, "written"))

	// A lock holds against the same file named through dot segments.
	require.Equal(t, http.StatusOK, do("bob", "LOCK", "/report.txt", map[string]string{"Depth": "0"}, exclusiveWriteLock))
	for _, path := range []string{"/report.txt", "/../report.txt", "/%2e%2e/report.txt"} {
		require.Equal(t, http.StatusLocked, do("bob", "PUT", path, nil, "written"), path)
		require.Equal(t, http.StatusLocked, do("bob", "DELETE", path, nil, ""), path)
	}

	data, err := os.ReadFile(filepath.Join(dir, "bob", "report.txt"))
	require.NoError(t, err)
	require.Equal(t, "bob", string(data))
}

// TestServerMultiDirectoriesRootLock covers a lock on the virtual root, which
// has no backing path and covered every user's directory.
func TestServerMultiDirectoriesRootLock(t *testing.T) {
	t.Parallel()

	docs := makeTestDirectory(t, map[string][]byte{"a.txt": []byte("a")})
	other := makeTestDirectory(t, map[string][]byte{"b.txt": []byte("b")})

	srv := makeTestServer(t, fmt.Sprintf(`
permissions: none
users:
  - username: carol
    password: '{bcrypt}$2a$04$HU/mHniQ5pjHQLF0LbUZVeTzYS4zASlMDGNyhIFCq/LRyPIe.WBZ6'
    permissions: CRUD
    directories:
      - name: docs
        path: %s
  - username: bob
    password: '{bcrypt}$2a$04$LH8Pc1ZiUB9Uw6SrCGlwROE1YjuXnug4CLvfuCkejfLGtrhDNo8K.'
    directory: %s
    permissions: CRUD
`, docs, other))
	defer srv.Close()

	for _, path := range []string{"/", "/docs/.."} {
		code, _ := doRequest(t, "LOCK", srv.URL+path, "carol", "carol", nil, exclusiveWriteLock)
		require.Equal(t, http.StatusForbidden, code, path)
	}

	code, _ := doRequest(t, "PUT", srv.URL+"/b.txt", "bob", "bob", nil, "written")
	require.Equal(t, http.StatusCreated, code)

	// A mount still locks.
	code, _ = doRequest(t, "LOCK", srv.URL+"/docs", "carol", "carol", nil, exclusiveWriteLock)
	require.Equal(t, http.StatusOK, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/docs/a.txt", "carol", "carol", nil, "written")
	require.Equal(t, http.StatusLocked, code)
}

// TestServerMoveSubmittingSourceToken covers a MOVE that submits only the
// source's lock token, as Windows does when saving, which failed with 412.
func TestServerMoveSubmittingSourceToken(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"original.txt": []byte("old"),
		"tmp.txt":      []byte("new"),
	})

	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	lock := func(path string) string {
		t.Helper()
		code, body := doRequest(t, "LOCK", srv.URL+path, "", "", map[string]string{"Depth": "0"}, exclusiveWriteLock)
		require.Equal(t, http.StatusOK, code)
		_, token, _ := strings.Cut(body, "<D:locktoken><D:href>")
		token, _, _ = strings.Cut(token, "</D:href>")
		return token
	}

	move := func(token string) int {
		t.Helper()
		code, _ := doRequest(t, "MOVE", srv.URL+"/tmp.txt", "", "", map[string]string{
			"Destination": srv.URL + "/original.txt",
			"Overwrite":   "T",
			"If":          "(<" + token + ">)",
		}, "")
		return code
	}

	source := lock("/tmp.txt")

	// A destination locked by someone else still refuses it.
	other := lock("/original.txt")
	require.Equal(t, http.StatusPreconditionFailed, move(source))

	data, err := os.ReadFile(filepath.Join(dir, "original.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(data))

	code, _ := doRequest(t, "UNLOCK", srv.URL+"/original.txt", "", "", map[string]string{"Lock-Token": "<" + other + ">"}, "")
	require.Equal(t, http.StatusNoContent, code)

	require.Equal(t, http.StatusNoContent, move(source))

	data, err = os.ReadFile(filepath.Join(dir, "original.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(data))

	// The destination is not left locked.
	lock("/original.txt")
}

// TestServerDestinationIsSource covers a destination naming the source itself,
// or a folder holding it, which upstream removed before moving or copying onto
// it, and one inside it.
func TestServerDestinationIsSource(t *testing.T) {
	t.Parallel()

	for name, config := range map[string]string{
		"directory":   "directory: %s",
		"directories": "directories:\n  - m: %s",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := makeTestDirectory(t, map[string][]byte{
				"readme.md":  []byte("readme"),
				"docs/a.txt": []byte("a"),
			})

			srv := makeTestServer(t, fmt.Sprintf(config, dir)+"\npermissions: CRUD")
			defer srv.Close()

			base := srv.URL
			if name == "directories" {
				base += "/m"
			}

			// A trailing slash names the same folder on any disk.
			code, _ := doRequest(t, "COPY", base+"/docs/", "", "", map[string]string{"Destination": base + "/docs"}, "")
			require.Equal(t, http.StatusForbidden, code)
			require.FileExists(t, filepath.Join(dir, "docs", "a.txt"))

			// So does the folder holding the source, or one inside it.
			for src, dst := range map[string]string{"/docs/a.txt": "/docs", "/docs": "/docs/sub"} {
				for _, method := range []string{"MOVE", "COPY"} {
					code, _ = doRequest(t, method, base+src, "", "", map[string]string{
						"Destination": base + dst,
						"Overwrite":   "T",
					}, "")
					require.Equal(t, http.StatusForbidden, code, method+" "+src)
				}
			}
			require.FileExists(t, filepath.Join(dir, "docs", "a.txt"))
			require.NoDirExists(t, filepath.Join(dir, "docs", "sub"))

			if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
				t.Skip("backing file system distinguishes path case")
			}

			for src, dst := range map[string]string{"/readme.md": "/README.md", "/docs/": "/DOCS/"} {
				code, _ = doRequest(t, "COPY", base+src, "", "", map[string]string{"Destination": base + dst}, "")
				require.Equal(t, http.StatusForbidden, code, src)

				code, _ = doRequest(t, "MOVE", base+src, "", "", map[string]string{
					"Destination": base + dst,
					"Overwrite":   "T",
				}, "")
				require.Equal(t, http.StatusCreated, code, src)
			}

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			require.ElementsMatch(t, []string{"README.md", "DOCS"}, names)

			data, err := os.ReadFile(filepath.Join(dir, "DOCS", "a.txt"))
			require.NoError(t, err)
			require.Equal(t, "a", string(data))
		})
	}
}

// TestServerDestinationInNestedMount covers a mount inside another, whose request
// paths do not show that one holds the other.
func TestServerDestinationInNestedMount(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"x/y/a.txt": []byte("a")})
	srv := makeTestServer(t, fmt.Sprintf("directories:\n  - data: %s\n  - proj: %s\npermissions: CRUD", dir, filepath.Join(dir, "x", "y")))
	defer srv.Close()

	for src, dst := range map[string]string{"/proj/a.txt": "/data/x", "/data/x": "/proj/b"} {
		for _, method := range []string{"MOVE", "COPY"} {
			code, _ := doRequest(t, method, srv.URL+src, "", "", map[string]string{
				"Destination": srv.URL + dst,
				"Overwrite":   "T",
			}, "")
			require.Equal(t, http.StatusForbidden, code, method+" "+src)
		}
	}
	require.FileExists(t, filepath.Join(dir, "x", "y", "a.txt"))
	require.NoDirExists(t, filepath.Join(dir, "x", "y", "b"))
}

// TestServerRulesCaseInsensitiveFilesystem covers a rule being evaded by asking
// for a differently cased spelling of the same file.
func TestServerRulesCaseInsensitiveFilesystem(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{"secret/flag.txt": []byte("secret")})

	if _, err := os.Stat(filepath.Join(dir, "SECRET", "flag.txt")); err != nil {
		t.Skip("backing file system distinguishes path case")
	}

	// A regex rule has to follow the file system too, or it is evaded the same
	// way while looking like it denies the path.
	for _, rule := range []string{`path: "/secret/"`, `regex: "^/secret/"`} {
		srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: CRUD
rules:
  - %s
    permissions: none
`, dir, rule))

		for _, path := range []string{"/secret/flag.txt", "/SECRET/flag.txt", "/Secret/flag.txt"} {
			code, _ := doRequest(t, "GET", srv.URL+path, "", "", nil, "")
			require.Equal(t, http.StatusForbidden, code, rule, path)

			code, _ = doRequest(t, "DELETE", srv.URL+path, "", "", nil, "")
			require.Equal(t, http.StatusForbidden, code, rule, path)
		}

		srv.Close()
	}

	require.FileExists(t, filepath.Join(dir, "secret", "flag.txt"))
}

func TestServerRulesEmptyPrefixDestination(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"public/a.txt": []byte("a"),
		"public/b.txt": []byte("b"),
		"secret/x.txt": []byte("secret"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
prefix: ""
permissions: CRUD
rules:
  - path: "/secret/"
    permissions: none
`, dir))
	defer srv.Close()

	// RFC 4918 has Destination as an absolute URI, so the host must not end up
	// in the value the rules are matched against.
	for name, destination := range map[string]string{
		"absolute":  srv.URL + "/secret/moved.txt",
		"bare path": "/secret/moved.txt",
		"dot":       srv.URL + "/public/%2e%2e/secret/moved.txt",
	} {
		req, err := http.NewRequest("MOVE", srv.URL+"/public/a.txt", nil)
		require.NoError(t, err)
		req.Header.Set("Destination", destination)
		req.Header.Set("Overwrite", "T")

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusForbidden, resp.StatusCode, name)
	}

	// A destination outside any rule must still work.
	req, err := http.NewRequest("MOVE", srv.URL+"/public/b.txt", nil)
	require.NoError(t, err)
	req.Header.Set("Destination", srv.URL+"/public/moved.txt")
	req.Header.Set("Overwrite", "T")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestServerListingEnabled(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"file1.txt":   []byte("content1"),
		"file2.txt":   []byte("content2"),
		"subdir/test": []byte("test"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
`, dir))
	defer srv.Close()

	// Test GET request to root - should return HTML
	resp, err := http.Get(srv.URL + "/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	bodyStr := string(body)

	require.Contains(t, bodyStr, "<!DOCTYPE html>")
	require.Contains(t, bodyStr, "file1.txt")
	require.Contains(t, bodyStr, "file2.txt")
	require.Contains(t, bodyStr, "subdir")
	require.Contains(t, bodyStr, `<table id="list">`)
}

func TestServerListingHideParentDir(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"subdir/file.txt": []byte("content"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
  hide_parent_dir: true
`, dir))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/subdir/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	bodyStr := string(body)

	require.NotContains(t, bodyStr, `href="../"`)
	require.Contains(t, bodyStr, `td colspan="2" class="link"`)
	require.Contains(t, bodyStr, `td class="size"`)
	require.Contains(t, bodyStr, `td class="date"`)
}

func TestServerListingDisabled(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"file1.txt": []byte("content1"),
	})

	for name, extra := range map[string]string{
		"Default":  "",
		"Explicit": "listing:\n  enabled: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := makeTestServer(t, fmt.Sprintf("directory: %s\npermissions: R\n%s", dir, extra))
			defer srv.Close()

			// Test GET request to root - should return 207 Multi-Status (PROPFIND)
			resp, err := http.Get(srv.URL + "/")
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(t, http.StatusMultiStatus, resp.StatusCode)
			require.Contains(t, resp.Header.Get("Content-Type"), "text/xml")
		})
	}
}

func TestServerListingWithHeader(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"file.txt": []byte("content"),
	})

	customHeader := "<!DOCTYPE html><html><head></head><body><h1>Welcome to my WebDAV Server</h1>"
	customFooter := "</body></html>"
	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
  header: %q
  footer: %q
`, dir, customHeader, customFooter))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	bodyStr := string(body)

	require.Contains(t, bodyStr, customHeader)
	require.NotContains(t, bodyStr, "Index of")
}

func TestServerListingRedirectsToTrailingSlash(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"subdir/file.txt":     []byte("content"),
		"evil.com/file.txt":   []byte("content"),
		"with space/file.txt": []byte("content"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
`, dir))
	defer srv.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	for requestPath, location := range map[string]string{
		"/subdir":         "/subdir/",
		"/subdir?C=S&O=A": "/subdir/?C=S&O=A",
		"//evil.com":      "/evil.com/",
		"/with%20space":   "/with%20space/",
	} {
		resp, err := client.Get(srv.URL + requestPath)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusMovedPermanently, resp.StatusCode, requestPath)
		require.Equal(t, location, resp.Header.Get("Location"), requestPath)
	}
}

func TestServerListingWithFooter(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"file.txt": []byte("content"),
	})

	customHeader := "<!DOCTYPE html><html><head></head><body>"
	customFooter := "<p>Copyright 2026 - My Company</p></body></html>"
	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
  header: %q
  footer: %q
`, dir, customHeader, customFooter))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	bodyStr := string(body)

	require.Contains(t, bodyStr, customFooter)
}

func TestServerListingSortQuery(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"small.txt":  []byte("1"),
		"medium.txt": []byte("12345"),
		"large.txt":  []byte("123456789"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
`, dir))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/?C=S&O=D")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	bodyStr := string(body)

	largePos := strings.Index(bodyStr, "large.txt")
	mediumPos := strings.Index(bodyStr, "medium.txt")
	smallPos := strings.Index(bodyStr, "small.txt")
	require.True(t, largePos >= 0 && mediumPos >= 0 && smallPos >= 0)
	require.True(t, largePos < mediumPos && mediumPos < smallPos)
}

func TestServerListingHidesForbiddenEntries(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"public.txt":      []byte("public"),
		"secret/flag.txt": []byte("flag"),
		"hidden.txt":      []byte("hidden"),
	})

	srv := makeTestServer(t, fmt.Sprintf(`
directory: %s
permissions: R
listing:
  enabled: true
rules:
  - path: /secret/
    permissions: none
  - path: /hidden.txt
    permissions: none
`, dir))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	bodyStr := string(body)

	require.Contains(t, bodyStr, "public.txt")
	require.NotContains(t, bodyStr, "secret")
	require.NotContains(t, bodyStr, "hidden.txt")

	resp, err = http.Get(srv.URL + "/secret/")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestGetRealRemoteIP(t *testing.T) {
	t.Parallel()

	ip := func(behindProxy bool, forwarded ...string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "10.0.0.1:1234"
		for _, v := range forwarded {
			r.Header.Add("X-Forwarded-For", v)
		}
		return getRealRemoteIP(r, behindProxy)
	}

	require.Equal(t, "10.0.0.1:1234", ip(false, "6.6.6.6"))
	require.Equal(t, "10.0.0.1:1234", ip(true))
	require.Equal(t, "1.2.3.4", ip(true, "1.2.3.4"))

	// Anything before the proxy's own entry came from the client.
	require.Equal(t, "1.2.3.4", ip(true, "6.6.6.6, 1.2.3.4"))
	require.Equal(t, "1.2.3.4", ip(true, "6.6.6.6", "1.2.3.4"))
}

func TestServerLockFoldsNames(t *testing.T) {
	t.Parallel()

	dir := makeTestDirectory(t, map[string][]byte{
		"Doc.txt":       []byte("doc"),
		"caf\u00e9.txt": []byte("cafe"),
		"readme.md":     []byte("readme"),
		"Dir/f.txt":     []byte("nested"),
	})

	srv := makeTestServer(t, "directory: "+dir+"\npermissions: CRUD")
	defer srv.Close()

	lock := func(path string) string {
		t.Helper()
		code, body := doRequest(t, "LOCK", srv.URL+path, "", "", map[string]string{
			"Depth":        "0",
			"Content-Type": "application/xml",
		}, exclusiveWriteLock)
		require.Equal(t, http.StatusOK, code)
		_, token, _ := strings.Cut(body, "<D:locktoken><D:href>")
		token, _, _ = strings.Cut(token, "</D:href>")
		require.NotEmpty(t, token)
		return token
	}

	docToken := lock("/Doc.txt")

	code, _ := doRequest(t, "PUT", srv.URL+"/doc.txt", "", "", nil, "updated")
	require.Equal(t, http.StatusLocked, code)

	code, _ = doRequest(t, "DELETE", srv.URL+"/DOC.TXT", "", "", nil, "")
	require.Equal(t, http.StatusLocked, code)

	// A refresh reports the name as locked.
	code, body := doRequest(t, "LOCK", srv.URL+"/doc.txt", "", "", map[string]string{
		"If": "(<" + docToken + ">)",
	}, "")
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, "<D:lockroot><D:href>/Doc.txt</D:href></D:lockroot>")

	code, _ = doRequest(t, "PUT", srv.URL+"/doc.txt", "", "", map[string]string{
		"If": "(<" + docToken + ">)",
	}, "updated")
	require.Equal(t, http.StatusCreated, code)

	cafeToken := lock("/caf\u00e9.txt")
	code, _ = doRequest(t, "PUT", srv.URL+"/cafe\u0301.txt", "", "", nil, "nfd")
	require.Equal(t, http.StatusLocked, code)

	code, _ = doRequest(t, "PUT", srv.URL+"/cafe\u0301.txt", "", "", map[string]string{
		"If": "(<" + cafeToken + ">)",
	}, "nfd")
	require.Equal(t, http.StatusCreated, code)

	// A rename changing only case holds one name for both ends.
	code, _ = doRequest(t, "MOVE", srv.URL+"/readme.md", "", "", map[string]string{
		"Destination": srv.URL + "/README.md",
	}, "")
	require.NotEqual(t, http.StatusLocked, code)

	// A lock inside a folder blocks deleting it under another case.
	_ = lock("/Dir/f.txt")
	code, _ = doRequest(t, "DELETE", srv.URL+"/dir", "", "", nil, "")
	require.Equal(t, http.StatusLocked, code)
}
