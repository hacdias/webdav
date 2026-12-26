package lib

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/cors"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/net/webdav"
)

type handlerUser struct {
	User
	handler  webdav.Handler
	fs       permissionsFS
	verified atomic.Pointer[[sha256.Size]byte]
}

type Handler struct {
	noPassword  bool
	noSniff     bool
	behindProxy bool
	hsts        string
	listing     Listing
	user        *handlerUser
	users       map[string]*handlerUser
	// decoyHash is checked for unknown users, so they take as long to refuse as known ones.
	decoyHash []byte
}

func NewHandler(c *Config) (http.Handler, error) {
	ls := webdav.NewMemLS()

	logFunc := func(r *http.Request, err error) {
		lZap := getRequestLogger(r, c.BehindProxy)
		lZap.Debug("handle webdav request", zap.String("method", r.Method), zap.String("path", r.URL.Path), zap.Error(err))
	}

	h := &Handler{
		noPassword:  c.NoPassword,
		noSniff:     c.NoSniff,
		behindProxy: c.BehindProxy,
		hsts:        c.HSTS,
		listing:     c.Listing,
		user:        newHandlerUser(User{UserPermissions: c.UserPermissions}, c, ls, logFunc),
		users:       map[string]*handlerUser{},
	}

	for _, u := range c.Users {
		h.users[u.Username] = newHandlerUser(u, c, ls, logFunc)

		if hash, ok := strings.CutPrefix(u.Password, "{bcrypt}"); ok && !c.NoPassword {
			h.decoyHash = []byte(hash)
		}
	}

	if len(c.Users) == 0 {
		zap.L().Warn("unprotected config: no users have been set, so no authentication will be used")
	}

	if c.NoPassword {
		zap.L().Warn("unprotected config: password check is disabled, only intended when delegating authentication to another service")
	}

	files := []string{c.configFile}
	if c.TLS {
		files = append(files, c.Key)
	}
	if c.Listing.Enabled {
		files = append(files, c.Listing.HeaderFile, c.Listing.FooterFile)
	}
	for _, output := range c.Log.Outputs {
		// Besides paths, log outputs can be stdout, stderr or a URL.
		if output != "stdout" && output != "stderr" && !strings.Contains(output, "://") {
			files = append(files, output)
		}
	}

	for _, file := range files {
		if file == "" {
			continue
		}

		// The listing files are read relative to the working directory.
		if file, err := filepath.Abs(file); err == nil && c.serves(file) {
			zap.L().Warn("unprotected config: file is inside a served directory, so users may read or replace it", zap.String("file", file))
		}
	}

	if c.CORS.Enabled {
		return cors.New(cors.Options{
			AllowCredentials:    c.CORS.Credentials,
			AllowPrivateNetwork: c.CORS.AllowPrivateNetwork,
			AllowedOrigins:      c.CORS.AllowedOrigins,
			AllowedMethods:      c.CORS.AllowedMethods,
			AllowedHeaders:      c.CORS.AllowedHeaders,
			ExposedHeaders:      c.CORS.ExposedHeaders,
			OptionsPassthrough:  false,
		}).Handler(h), nil
	}

	return h, nil
}

// newHandlerUser prepares a user for serving, keeping the unwrapped file system
// alongside the handler.
func newHandlerUser(u User, c *Config, ls webdav.LockSystem, logFunc func(*http.Request, error)) *handlerUser {
	fs := permissionsFS{fs: buildFileSystem(u.UserPermissions, c.NoSniff), perms: u.UserPermissions}

	return &handlerUser{
		User:    u,
		handler: buildWebdavHandler(u.UserPermissions, fs, c.Prefix, ls, logFunc),
		fs:      fs,
	}
}

// buildFileSystem creates the unfiltered [webdav.FileSystem] for a set of user
// permissions, selecting between single-directory and multi-directory backing
// depending on whether directories are configured.
func buildFileSystem(p UserPermissions, noSniff bool) webdav.FileSystem {
	if p.useDirectories {
		return multiDir{
			mounts:  p.Directories,
			noSniff: noSniff,
		}
	}

	return Dir{
		Dir:     webdav.Dir(p.Directory),
		noSniff: noSniff,
	}
}

// buildWebdavHandler creates the [webdav.Handler] for a set of user permissions.
func buildWebdavHandler(p UserPermissions, fs permissionsFS, prefix string, ls webdav.LockSystem, logFunc func(*http.Request, error)) webdav.Handler {
	h := webdav.Handler{
		Prefix:     prefix,
		Logger:     logFunc,
		FileSystem: fs,
	}

	if p.useDirectories {
		h.LockSystem = newMultiDirLockSystem(ls, p.Directories)
	} else {
		h.LockSystem = newLockSystem(ls, p.Directory)
	}

	return h
}

// ServeHTTP determines if the request is for this plugin, and if all prerequisites are met.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := h.user

	lZap := getRequestLogger(r, h.behindProxy)

	if h.hsts != "" && r.TLS != nil {
		w.Header().Set("Strict-Transport-Security", h.hsts)
	}

	// Unauthenticated health check for container healthchecks.
	if (r.Method == "GET" || r.Method == "HEAD") && r.URL.Path == path.Join("/", h.user.handler.Prefix, "__webdav__/health") {
		return
	}

	// Authentication
	if len(h.users) > 0 {
		w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)

		// Gets the correct user for this request.
		username, password, ok := r.BasicAuth()
		if !ok {
			http.Error(w, "Not authorized", http.StatusUnauthorized)
			return
		}

		user, ok = h.users[username]
		if !ok {
			if h.decoyHash != nil {
				_ = bcrypt.CompareHashAndPassword(h.decoyHash, []byte(password))
			}

			// Log invalid username
			lZap.Info("invalid username", zap.String("username", username))
			http.Error(w, "Not authorized", http.StatusUnauthorized)
			return
		}

		if !h.noPassword && !user.checkPassword(password) {
			// Log invalid password
			lZap.Info("invalid password", zap.String("username", username))
			http.Error(w, "Not authorized", http.StatusUnauthorized)
			return
		}

		// Log successful authorization
		lZap.Debug("user authorized", zap.String("username", username))
	}

	// Convert the HTTP request into an internal request type
	req, err := newRequest(r, h.user.handler.Prefix)
	if err != nil {
		lZap.Info("invalid request path or destination", zap.Error(err))
		http.Error(w, "Invalid request path or destination", http.StatusBadRequest)
		return
	}

	fileExists := func(filename string) bool {
		_, err := user.fs.Stat(r.Context(), filename)
		return !os.IsNotExist(err)
	}

	// Checks for user permissions relatively to this PATH.
	allowed := user.Allowed(req, fileExists)

	lZap.Debug("allowed & method & path", zap.Bool("allowed", allowed), zap.String("method", r.Method), zap.String("path", r.URL.Path))

	if !allowed {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// The virtual root has no backing path, so its lock would cover every user's.
	if r.Method == "LOCK" && user.useDirectories && req.path == "/" {
		lZap.Info("denied a lock on the virtual root")
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// Upstream acts on the lock a token names wherever it is, so it must cover this path.
	if token := lockToken(r); token != "" {
		release, err := user.handler.LockSystem.Confirm(time.Now(), req.path, "", webdav.Condition{Token: token})
		if err != nil {
			// What upstream answers when no such lock exists.
			status := http.StatusConflict
			if r.Method == "LOCK" {
				status = http.StatusPreconditionFailed
			}
			w.WriteHeader(status)
			return
		}
		release()
	}

	// MOVE and DELETE act on a whole source subtree in one call, so every
	// descendant needs authorizing here. Reading COPY and PROPFIND out of the
	// source goes through permFS instead.
	//
	// A LOCK can cover a subtree too. Excerpt from RFC4918, section 9.10.3:
	//
	//		If the Depth header is set to infinity, then the resource specified
	//		in the Request-URI along with all its members, all the way down the
	//		hierarchy, are to be locked.
	//
	//		If no Depth header is submitted on a LOCK request, then the request
	//		MUST act as if a "Depth:infinity" had been submitted.
	//
	// A refresh keeps the scope the lock already has. From section 9.10.2:
	//
	//		This request MUST NOT have a body [...]. A server MUST ignore the
	//		Depth header on a LOCK refresh.
	//
	// Section 9.10.3 also asks for a Multi-Status naming the member that failed,
	// which would disclose a path the rules hide, so this answers 403.
	if r.Method == "MOVE" || r.Method == "DELETE" ||
		(r.Method == "LOCK" && r.Header.Get("Depth") != "0" && r.ContentLength != 0) {
		// A rename also creates every descendant under the destination.
		var dst string
		if r.Method == "MOVE" {
			dst = req.destination
		}

		ok, err := user.fs.allowedThroughout(r.Context(), req.path, dst, func(p Permissions) bool {
			return p.Allowed(req, fileExists)
		})
		if err != nil {
			lZap.Error("could not authorize subtree", zap.String("path", req.path), zap.Error(err))
			w.WriteHeader(http.StatusForbidden)
			return
		}

		if !ok {
			lZap.Info("denied by a rule on a descendant", zap.String("method", r.Method), zap.String("path", req.path))
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}

	// Excerpt from RFC4918, section 9.9.3, on MOVE:
	//
	//		If a resource exists at the destination and the Overwrite header is
	//		"T", then prior to performing the move, the server MUST perform a
	//		DELETE with "Depth: infinity" on the destination resource.
	//
	// And from section 9.8.4, on COPY:
	//
	//		When a collection is overwritten, the membership of the destination
	//		collection after the successful COPY request MUST be the same
	//		membership as the source collection immediately before the COPY.
	//
	// Either way whatever the destination collection held is gone, which
	// golang.org/x/net/webdav carries out as a RemoveAll before the rename or
	// the copy. Writing over a file is an update, already authorized by Allowed,
	// but removing a collection takes everything under it. Nothing writes to
	// those descendants, they are only destroyed, so authorize the destination
	// the way DELETE on that collection would be.
	if (r.Method == "MOVE" || r.Method == "COPY") && req.destination != "" {
		info, err := user.fs.Stat(r.Context(), req.destination)
		if err == nil && info.IsDir() {
			deletable := func(p Permissions) bool { return p.Delete }

			// allowedThroughout reaches descendants only, and the destination
			// check in Allowed covers the collection itself as an update rather
			// than a delete, so that is checked here.
			ok := user.allowedAt(req.destination, deletable)
			if ok {
				ok, err = user.fs.allowedThroughout(r.Context(), req.destination, "", deletable)
				if err != nil {
					lZap.Error("could not authorize destination subtree", zap.String("destination", req.destination), zap.Error(err))
					w.WriteHeader(http.StatusForbidden)
					return
				}
			}

			if !ok {
				lZap.Info("denied by a rule on the destination collection", zap.String("method", r.Method), zap.String("destination", req.destination))
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
	}

	// Allowed covers the destination itself, not the descendants a copy creates under it.
	if r.Method == "COPY" && r.Header.Get("Depth") != "0" && req.destination != "" {
		ok, err := user.fs.creatableThroughout(r.Context(), req.path, req.destination)
		if err != nil {
			lZap.Error("could not authorize destination descendants", zap.String("destination", req.destination), zap.Error(err))
			w.WriteHeader(http.StatusForbidden)
			return
		}

		if !ok {
			lZap.Info("denied by a rule under the destination", zap.String("method", r.Method), zap.String("destination", req.destination))
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}

	if r.Method == "HEAD" {
		w = responseWriterNoBody{w}
	}

	// Excerpt from RFC4918, section 9.4:
	//
	// 		GET, when applied to a collection, may return the contents of an
	//		"index.html" resource, a human-readable view of the contents of
	//		the collection, or something else altogether.
	//
	//    Similarly, since the definition of HEAD is a GET without a response
	// 		message body, the semantics of HEAD are unmodified when applied to
	// 		collection resources.
	//
	// GET (or HEAD), when applied to collection, will serve directory listing
	// if listing is enabled, otherwise return same as PROPFIND method.
	if r.Method == "GET" || r.Method == "HEAD" {
		info, err := user.fs.Stat(r.Context(), req.path)
		if err == nil && info.IsDir() {
			if h.listing.Enabled {
				// The listing uses relative links, which only resolve correctly
				// under a trailing slash. The target is relative so http.Redirect
				// cleans it, keeping a path such as "//host" from leaving the site.
				if !strings.HasSuffix(r.URL.Path, "/") {
					target := "./" + path.Base(r.URL.EscapedPath()) + "/"
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusMovedPermanently)
					return
				}

				sorting := ParseListingSortQuery(r.URL.Query())
				html, err := RenderListing(
					r.Context(),
					user.fs,
					req.path,
					sorting,
					h.listing,
				)
				if err != nil {
					lZap.Error("failed to render directory listing", zap.Error(err))
					http.Error(w, "Failed to render directory listing", http.StatusInternalServerError)
					return
				}

				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == "GET" {
					w.WriteHeader(http.StatusOK)
					if _, err := w.Write([]byte(html)); err != nil {
						lZap.Error("failed to write directory listing", zap.Error(err))
					}
				} else {
					// HEAD: write headers only
					w.WriteHeader(http.StatusOK)
				}
				return
			}

			r.Method = "PROPFIND"

			if r.Header.Get("Depth") == "" {
				r.Header.Add("Depth", "1")
			}
		} else if typer, ok := info.(webdav.ContentTyper); ok && err == nil && h.noSniff {
			// Upstream serves files with [http.ServeContent], which sniffs when no type is set.
			if contentType, err := typer.ContentType(r.Context()); err == nil {
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("X-Content-Type-Options", "nosniff")
			}
		}
	}

	if r.Method == "OPTIONS" {
		user.handleOptions(w, r, req.path)
		return
	}

	if r.Method == "PATCH" || (r.Method == "PUT" && r.Header.Get("Content-Range") != "") {
		user.handlePartialUpdate(w, r, req.path)
		return
	}

	// Upstream ignores If-Match and If-None-Match on PUT.
	preconditionsHold := func() bool {
		if r.Header.Get("If-Match") == "" && r.Header.Get("If-None-Match") == "" {
			return true
		}

		info, err := user.fs.Stat(r.Context(), req.path)
		if etag, status, err := user.checkPreconditions(r, err == nil, info); err != nil {
			if etag != "" {
				w.Header().Set("ETag", etag)
			}
			http.Error(w, err.Error(), status)
			return false
		}

		return true
	}

	// Checked before the body too, so a refused upload need not be sent.
	if r.Method == "PUT" && !preconditionsHold() {
		return
	}

	if r.Method == http.MethodPut && r.Body != http.NoBody {
		// Upstream truncates the destination before reading the request body.
		body, err := os.CreateTemp("", "webdav-put-*")
		if err != nil {
			lZap.Error("could not stage PUT body", zap.Error(err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		defer func() {
			_ = body.Close()
			_ = os.Remove(body.Name())
		}()

		_, err = io.Copy(body, r.Body)
		// Writes to body fail with [os.PathError], so anything else is the client's.
		if err != nil && !errors.As(err, new(*os.PathError)) {
			lZap.Debug("incomplete PUT body", zap.Error(err))
			http.Error(w, "incomplete PUT body", http.StatusBadRequest)
			return
		}
		if err == nil {
			_, err = body.Seek(0, io.SeekStart)
		}
		if err != nil {
			lZap.Error("could not stage PUT body", zap.Error(err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		r.Body = body

		// The destination may have been created or removed while reading the body.
		if !user.Allowed(req, fileExists) {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		if !preconditionsHold() {
			return
		}
	}

	// Keeps uploaded pages from acting with the viewer's credentials.
	w.Header().Set("Content-Security-Policy", "sandbox")

	// Excerpt from RFC4918, section 9.1:
	//
	//		In practice, support for infinite-depth requests MAY be disabled, due to
	//		the performance and security concerns associated with this behavior.
	//		Servers SHOULD treat a request without a Depth header as if a
	//		"Depth: infinity" header was included.
	//
	// And from section 9.1.1:
	//
	//		403 Forbidden - A server MAY reject PROPFIND requests on collections with
	//		depth header of "Infinity", in which case it SHOULD use this error with
	//		the precondition code 'propfind-finite-depth' inside the error body.
	if depth := r.Header.Get("Depth"); r.Method == "PROPFIND" && (depth == "" || strings.EqualFold(depth, "infinity")) {
		if info, err := user.fs.Stat(r.Context(), req.path); err == nil && info.IsDir() {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`))
			return
		}
	}

	// RFC 4918 lets the server pick a shorter timeout, so a crashed client's lock expires.
	if r.Method == "LOCK" {
		r.Header.Set("Timeout", capLockTimeout(r.Header.Get("Timeout")))
	}

	// Upstream decodes these XML bodies into memory whole.
	if r.Method == "PROPFIND" || r.Method == "PROPPATCH" || r.Method == "LOCK" {
		r.Body = http.MaxBytesReader(w, r.Body, maxXMLBody)
	}

	// Runs the WebDAV.
	handler := user.handler
	if ls, ok := handler.LockSystem.(*lockSystem); ok {
		handler.LockSystem = ls.forRequest(r, req)
	}
	if r.Method == "PROPFIND" {
		handler.FileSystem = propfindFS{FileSystem: handler.FileSystem, infos: map[string]os.FileInfo{}}
	}

	// Upstream removes an existing destination first, and copies a folder into
	// itself without end, so the destination must not be the source, hold it or
	// sit inside it. Names differing only in case can be one entry on a
	// case-insensitive disk.
	if (r.Method == "MOVE" || r.Method == "COPY") && req.destination != "" {
		if r.Method == "MOVE" && user.sameEntry(req.path, req.destination) {
			handler.FileSystem = renameFS{FileSystem: handler.FileSystem, dst: req.destination}
		} else if user.overlaps(req.path, req.destination) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	handler.ServeHTTP(w, r)
}

// maxLockTimeout is the longest a lock lasts without a refresh, in seconds.
const maxLockTimeout = 3600

// maxXMLBody bounds request bodies upstream decodes as XML. Real ones are a few KB.
const maxXMLBody = 1 << 20

// capLockTimeout bounds the Timeout header of a LOCK, which upstream turns into a
// lock that never expires when it is missing or Infinite. The grammar is case
// insensitive and upstream is not, so the result is spelled canonically. Invalid
// values are left for upstream to refuse.
func capLockTimeout(header string) string {
	const prefix = "Second-"

	first, _, _ := strings.Cut(header, ",")
	first = strings.TrimSpace(first)

	seconds := uint64(maxLockTimeout)
	switch {
	case first == "" || strings.EqualFold(first, "Infinite"):
	case len(first) > len(prefix) && strings.EqualFold(first[:len(prefix)], prefix):
		n, err := strconv.ParseUint(first[len(prefix):], 10, 64)
		if err != nil {
			return header
		}
		seconds = min(n, maxLockTimeout)
	default:
		return header
	}

	return prefix + strconv.FormatUint(seconds, 10)
}

// getRequestLogger creates a zap.Logger using the request remote ip.
func getRequestLogger(r *http.Request, behindProxy bool) *zap.Logger {
	// Retrieve the real client IP address using the updated helper function
	remoteAddr := getRealRemoteIP(r, behindProxy)

	return zap.L().With(zap.String("remote_address", remoteAddr))
}

// getRealRemoteIP retrieves the client's actual IP address, considering reverse proxies.
// Only the last X-Forwarded-For entry, which the proxy appended, is trusted.
func getRealRemoteIP(r *http.Request, behindProxy bool) string {
	if values := r.Header.Values("X-Forwarded-For"); behindProxy && len(values) > 0 {
		last := values[len(values)-1]
		if i := strings.LastIndexByte(last, ','); i >= 0 {
			last = last[i+1:]
		}

		if ip := strings.TrimSpace(last); ip != "" {
			return ip
		}
	}
	return r.RemoteAddr
}

// lockToken returns the token an UNLOCK or a LOCK refresh names, as upstream reads it.
func lockToken(r *http.Request) string {
	switch {
	case r.Method == "UNLOCK":
		return strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Lock-Token"), "<"), ">")
	case r.Method == "LOCK" && r.ContentLength <= 0:
		if lists, ok := parsePartialIfHeader(r.Header.Get("If")); ok && len(lists) == 1 && len(lists[0].conditions) == 1 {
			return lists[0].conditions[0].Token
		}
	}
	return ""
}

type responseWriterNoBody struct {
	http.ResponseWriter
}

func (w responseWriterNoBody) Write(data []byte) (int, error) {
	return len(data), nil
}

// sameEntry reports whether the request paths a and b name one entry on disk,
// as names differing only in case do on a case-insensitive one.
func (p UserPermissions) sameEntry(a, b string) bool {
	pa, okA := p.backingPath(a)
	pb, okB := p.backingPath(b)
	if !okA || !okB || foldPath(pa) != foldPath(pb) {
		return false
	}

	infoA, errA := os.Lstat(pa)
	infoB, errB := os.Lstat(pb)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// overlaps reports whether the request paths a and b are one entry on disk, or
// one holds the other. Disk paths are compared, as a mount may sit inside another.
func (p UserPermissions) overlaps(a, b string) bool {
	pa, okA := p.backingPath(a)
	pb, okB := p.backingPath(b)
	if p.caseInsensitive {
		pa, pb = foldPath(pa), foldPath(pb)
	}
	return okA && okB && (inside(pa, pb) || inside(pb, pa))
}

// backingPath returns where the request path name is stored on disk.
func (p UserPermissions) backingPath(name string) (string, bool) {
	if !p.useDirectories {
		return filepath.Join(p.Directory, filepath.FromSlash(cleanName(name))), true
	}

	mount, rest, err := multiDir{mounts: p.Directories}.resolve(name)
	if err != nil {
		return "", false
	}
	return mount.filePath(rest), true
}

// renameFS answers a MOVE's destination as missing, so [webdav.Handler]
// renames the source onto it rather than removing it first.
type renameFS struct {
	webdav.FileSystem
	dst string
}

func (f renameFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if cleanName(name) == cleanName(f.dst) {
		return nil, os.ErrNotExist
	}
	return f.FileSystem.Stat(ctx, name)
}
