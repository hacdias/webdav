package lib

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/webdav"
)

var _ webdav.LockSystem = &lockSystem{}

const lockTokenPrefix = "urn:webdav:"

// lockStore is the [webdav.LockSystem] all users share, with the key that ties
// each token to its creator, as RFC 4918, section 6.4, asks.
type lockStore struct {
	ls  webdav.LockSystem
	key [32]byte
}

func newLockStore(ls webdav.LockSystem) *lockStore {
	s := &lockStore{ls: ls}
	_, _ = rand.Read(s.key[:])
	return s
}

// sign returns the token owner sees for the underlying token raw.
func (s *lockStore) sign(owner, raw string) string {
	return lockTokenPrefix + raw + ":" + base64.RawURLEncoding.EncodeToString(s.mac(owner, raw))
}

// verify returns the underlying token if token was signed for owner.
func (s *lockStore) verify(owner, token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, lockTokenPrefix)
	if !ok {
		return "", false
	}
	i := strings.LastIndexByte(rest, ':')
	if i <= 0 {
		return "", false
	}
	raw := rest[:i]
	got, err := base64.RawURLEncoding.DecodeString(rest[i+1:])
	if err != nil || !hmac.Equal(got, s.mac(owner, raw)) {
		return "", false
	}
	return raw, true
}

func (s *lockStore) mac(owner, raw string) []byte {
	h := hmac.New(sha256.New, s.key[:])
	_, _ = h.Write([]byte(owner))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(raw))
	return h.Sum(nil)[:16]
}

// lockSystem wraps a [webdav.LockSystem], mapping virtual request names to the
// real backing paths via resolve. This allows reusing the same
// [webdav.LockSystem] for multiple users with different base directories,
// meaning we can correctly lock the files across different users.
// Names are folded on every disk, so all users derive the same one per file.
type lockSystem struct {
	store     *lockStore
	owner     string
	resolve   func(name string) (string, error)
	unresolve func(root string) string

	// The paths a write changes, and whether its If header is tagged, set by forRequest.
	src, dst string
	tagged   bool
}

// newLockSystem returns a lockSystem for a single-directory user, resolving
// names relative to directory.
func newLockSystem(store *lockStore, directory, owner string) *lockSystem {
	return &lockSystem{
		store: store,
		owner: owner,
		resolve: func(name string) (string, error) {
			// Lock names share a slash-separated namespace across users, even
			// on Windows where filepath.Join would emit backslashes and break
			// descendant-lock matching in the underlying LockSystem. The name is
			// cleaned as [webdav.Dir] cleans it, or dot segments climb above directory.
			return foldPath(path.Join(filepath.ToSlash(directory), cleanName(name))), nil
		},
		unresolve: func(root string) string {
			if name, ok := trimDir(root, foldPath(filepath.ToSlash(directory))); ok {
				return name
			}
			return "/"
		},
	}
}

// newMultiDirLockSystem returns a lockSystem for a multi-directory user,
// resolving names against the real backing path of each mount.
func newMultiDirLockSystem(store *lockStore, mounts DirectoryMounts, owner string) *lockSystem {
	return &lockSystem{
		store: store,
		owner: owner,
		resolve: func(name string) (string, error) {
			if cleanName(name) == "/" {
				return "/", nil
			}

			mount, rest, err := multiDir{mounts: mounts}.resolve(name)
			if err != nil {
				return "", err
			}

			// filePath returns an OS-native path for real file operations; the
			// lock namespace must stay slash-separated so descendant locks match
			// on Windows.
			return foldPath(filepath.ToSlash(mount.filePath(rest))), nil
		},
		unresolve: func(root string) string {
			for _, mount := range mounts {
				if name, ok := trimDir(root, foldPath(filepath.ToSlash(mount.Path))); ok {
					return path.Join("/", mount.Name, name)
				}
			}
			return "/"
		},
	}
}

// forRequest returns l for one request.
func (l *lockSystem) forRequest(r *http.Request, req *request) *lockSystem {
	scoped := *l
	switch r.Method {
	case "PUT", "PATCH", "MKCOL", "PROPPATCH", "DELETE":
		scoped.src = req.path
	case "MOVE":
		scoped.src, scoped.dst = req.path, req.destination
	case "COPY":
		scoped.dst = req.destination
	default:
		return l
	}
	// Upstream reads an If header as tagged lists when it starts with one.
	scoped.tagged = strings.HasPrefix(strings.TrimSpace(r.Header.Get("If")), "<")
	return &scoped
}

// trimDir returns p as a rooted path within dir, reporting whether it is in dir.
func trimDir(p, dir string) (string, bool) {
	// Rooted as upstream roots lock names, which turns C:/data into /C:/data.
	rest, ok := strings.CutPrefix(p, strings.TrimSuffix(path.Clean("/"+dir), "/"))
	if !ok || rest != "" && rest[0] != '/' {
		return "", false
	}
	return "/" + strings.TrimPrefix(rest, "/"), true
}

func (l *lockSystem) Confirm(now time.Time, name0, name1 string, conditions ...webdav.Condition) (func(), error) {
	conditions = l.unwrap(conditions)

	// [webdav.Handler] strips a tag naming the root to "", which confirms nothing.
	if l.tagged && name0 == "" {
		name0 = "/"
	}

	names := []string{name0, name1, l.src, l.dst}
	for i, name := range names {
		if name == "" {
			continue
		}
		var err error
		if names[i], err = l.resolve(name); err != nil {
			return nil, err
		}
	}
	name0, name1, src, dst := names[0], names[1], names[2], names[3]

	if src == "" && dst == "" {
		return l.store.ls.Confirm(now, name0, name1, conditions...)
	}

	// The list must hold for the resource it names.
	release, err := l.store.ls.Confirm(now, cmp.Or(name0, name1), "", conditions...)
	if err != nil {
		return nil, err
	}
	release()

	// Upstream only checks that resource, which a tag can name apart from the
	// written ones. Each needs a submitted token, or no lock, as without an If header.
	if dst == src {
		dst = ""
	}
	release, err = l.store.ls.Confirm(now, src, dst, conditions...)
	if !errors.Is(err, webdav.ErrConfirmationFailed) {
		return release, err
	}

	var releases []func()
	releaseAll := func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
	for _, name := range []string{src, dst} {
		if name == "" {
			continue
		}
		release, err := l.store.ls.Confirm(now, name, "", conditions...)
		if errors.Is(err, webdav.ErrConfirmationFailed) {
			var token string
			token, err = l.store.ls.Create(now, webdav.LockDetails{Root: name, Duration: -1, ZeroDepth: true})
			release = func() { _ = l.store.ls.Unlock(now, token) }
		}
		if err != nil {
			releaseAll()
			return nil, webdav.ErrConfirmationFailed
		}
		releases = append(releases, release)
	}
	return releaseAll, nil
}

// Refresh maps the root back from the backing path, as [webdav.Handler] writes it into the response.
func (l *lockSystem) Refresh(now time.Time, token string, duration time.Duration) (webdav.LockDetails, error) {
	raw, ok := l.store.verify(l.owner, token)
	if !ok {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}

	details, err := l.store.ls.Refresh(now, raw, duration)
	if err == nil {
		details.Root = l.unresolve(details.Root)
	}
	return details, err
}

func (l *lockSystem) Create(now time.Time, details webdav.LockDetails) (token string, err error) {
	name := details.Root
	details.Root, err = l.resolve(name)
	if err != nil {
		return "", err
	}

	// [webdav.Handler] holds a MOVE's destination after its source, one name when
	// only case differs. It does not unlock an empty token.
	if details.Duration < 0 && l.src != "" && l.dst != "" && cleanName(name) == cleanName(l.dst) {
		if src, err := l.resolve(l.src); err == nil && src == details.Root {
			return "", nil
		}
	}

	raw, err := l.store.ls.Create(now, details)
	if err != nil {
		return "", err
	}
	return l.store.sign(l.owner, raw), nil
}

// Unlock answers a token of another user as one that does not exist.
func (l *lockSystem) Unlock(now time.Time, token string) error {
	raw, ok := l.store.verify(l.owner, token)
	if !ok {
		return webdav.ErrNoSuchLock
	}
	return l.store.ls.Unlock(now, raw)
}

// unwrap swaps the user's own tokens for the underlying ones and blanks the
// rest, and Not conditions, which [webdav.NewMemLS] would honor as tokens.
func (l *lockSystem) unwrap(conditions []webdav.Condition) []webdav.Condition {
	unwrapped := make([]webdav.Condition, len(conditions))
	for i, c := range conditions {
		unwrapped[i] = webdav.Condition{ETag: c.ETag}
		if raw, ok := l.store.verify(l.owner, c.Token); ok && !c.Not {
			unwrapped[i].Token = raw
		}
	}
	return unwrapped
}
