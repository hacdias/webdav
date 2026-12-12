package lib

import (
	"net/http/httptest"
	"net/url"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

func TestWindowsAlias(t *testing.T) {
	t.Parallel()

	for _, segment := range []string{
		"SUPERS~1",
		"CREDEN~1.TXT",
		"supers~12.txt",
		"secret.",
		"secret ",
		"...",
	} {
		require.True(t, windowsAlias(segment), segment)
	}

	// Names Office and editors create, which no short name looks like.
	for _, segment := range []string{
		"secret",
		"~$doc.docx",
		"~WRL0001.tmp",
		"file~",
		"a.~1~",
		"report~2024x",
		".hidden",
	} {
		require.False(t, windowsAlias(segment), segment)
	}
}

func TestLocalPath(t *testing.T) {
	t.Parallel()

	require.True(t, localPath("/"))
	require.True(t, localPath("/public/file.txt"))
	require.True(t, localPath("/public/"))

	// Elsewhere these are ordinary names, or fail to open, in both layers alike.
	windows := runtime.GOOS == "windows"
	for _, p := range []string{
		"/public/a\x00b",
		`/a\..\secret/file.txt`,
		"/secret::$INDEX_ALLOCATION/file.txt",
		"/con",
		"/SUPERS~1/file.txt",
		"/secret./file.txt",
		"/secret ",
		"/a\xffb",
	} {
		require.Equal(t, !windows, localPath(p), p)
	}
}

func TestStripPrefixWholeSegments(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ path, prefix, want string }{
		{"/dav", "/dav", ""},
		{"/dav/x.txt", "/dav", "/x.txt"},
		{"/dav/x.txt", "/dav/", "x.txt"},
		{"/x.txt", "/", "x.txt"},
	} {
		got, err := stripPrefix(tc.path, tc.prefix)
		require.NoError(t, err, tc.path)
		require.Equal(t, tc.want, got, tc.path)
	}

	for _, path := range []string{"/davfoo/x.txt", "/dav.txt", "/x.txt"} {
		_, err := stripPrefix(path, "/dav")
		require.Error(t, err, path)
	}
}

func TestNormalizeRequest(t *testing.T) {
	t.Parallel()

	nfdName := norm.NFD.String("ヨスガノソラ")
	req := httptest.NewRequest(
		"MOVE",
		"http://example.com/"+url.PathEscape(nfdName)+"/file.txt",
		nil,
	)
	req.Header.Set("Destination", "http://example.com/"+url.PathEscape(nfdName)+"/moved.txt")

	normalizeRequest(req)
	require.Equal(t, "/ヨスガノソラ/file.txt", req.URL.Path)
	require.Empty(t, req.URL.RawPath)
	require.Equal(t, "http://example.com/"+url.PathEscape("ヨスガノソラ")+"/moved.txt", req.Header.Get("Destination"))

	got, err := newRequest(req, "")
	require.NoError(t, err)
	require.Equal(t, "/ヨスガノソラ/file.txt", got.path)
	require.Equal(t, "/ヨスガノソラ/moved.txt", got.destination)

	// Already-NFC paths keep their original RawPath and Destination header untouched.
	nfcReq := httptest.NewRequest("MOVE", "http://example.com/a%20b/file.txt", nil)
	const rawDest = "http://example.com/a%20b/moved.txt"
	nfcReq.Header.Set("Destination", rawDest)
	rawPath := nfcReq.URL.RawPath

	normalizeRequest(nfcReq)
	require.Equal(t, rawPath, nfcReq.URL.RawPath)
	require.Equal(t, rawDest, nfcReq.Header.Get("Destination"))
}

func TestNewRequestNormalizesDecomposedUnicodePathAndDestination(t *testing.T) {
	t.Parallel()

	nfdPrefix := norm.NFD.String("デポ")
	nfdName := norm.NFD.String("ヨスガノソラ")
	req := httptest.NewRequest(
		"MOVE",
		"http://example.com/"+url.PathEscape(nfdPrefix)+"/"+url.PathEscape(nfdName)+"/file.txt",
		nil,
	)
	req.Header.Set("Destination", "http://example.com/"+url.PathEscape(nfdPrefix)+"/"+url.PathEscape(nfdName)+"/moved.txt")

	got, err := newRequest(req, "/デポ")
	require.NoError(t, err)
	require.Equal(t, "/ヨスガノソラ/file.txt", got.path)
	require.Equal(t, "/ヨスガノソラ/moved.txt", got.destination)
	require.True(t, norm.NFC.IsNormalString(got.path))
	require.True(t, norm.NFC.IsNormalString(got.destination))
}
