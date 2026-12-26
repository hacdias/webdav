package lib

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"maps"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

	// The locks by underlying token, which [webdav.NewMemLS] does not list, to
	// find those inside a folder.
	mu    sync.Mutex
	locks map[string]lockEntry
}

type lockEntry struct {
	root   string
	name   string    // As its creator sent it.
	expiry time.Time // Zero when it never expires.
}

func newLockStore(ls webdav.LockSystem) *lockStore {
	s := &lockStore{ls: ls, locks: map[string]lockEntry{}}
	_, _ = rand.Read(s.key[:])
	return s
}

func (s *lockStore) create(now time.Time, name string, details webdav.LockDetails) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := s.ls.Create(now, details)
	if err != nil {
		return "", err
	}
	maps.DeleteFunc(s.locks, func(_ string, e lockEntry) bool { return e.expired(now) })
	s.locks[raw] = lockEntry{root: details.Root, name: name, expiry: expiryAt(now, details.Duration)}
	return raw, nil
}

// refresh reports the root by the name its creator sent, the only user its token serves.
func (s *lockStore) refresh(now time.Time, raw string, duration time.Duration) (webdav.LockDetails, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.locks[raw]
	if !ok {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}

	details, err := s.ls.Refresh(now, raw, duration)
	if err == nil {
		e.expiry = expiryAt(now, duration)
		s.locks[raw] = e
		details.Root = e.name
	}
	return details, err
}

func (s *lockStore) unlock(now time.Time, raw string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.ls.Unlock(now, raw)
	if err == nil || errors.Is(err, webdav.ErrNoSuchLock) {
		delete(s.locks, raw)
	}
	return err
}

// lockedInside reports whether a lock inside the folder name has a token not
// among conditions.
func (s *lockStore) lockedInside(now time.Time, name string, conditions []webdav.Condition) bool {
	if name == "" {
		return false
	}
	prefix := strings.TrimSuffix(name, "/") + "/"

	s.mu.Lock()
	defer s.mu.Unlock()

	for raw, e := range s.locks {
		if strings.HasPrefix(e.root, prefix) && !e.expired(now) &&
			!slices.ContainsFunc(conditions, func(c webdav.Condition) bool { return c.Token == raw }) {
			return true
		}
	}
	return false
}

// expiryAt returns when a lock of duration expires, as [webdav.NewMemLS] counts it.
func expiryAt(now time.Time, duration time.Duration) time.Time {
	if duration < 0 {
		return time.Time{}
	}
	return now.Add(duration)
}

func (e lockEntry) expired(now time.Time) bool {
	return !e.expiry.IsZero() && !now.Before(e.expiry)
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
	store   *lockStore
	owner   string
	resolve func(name string) (string, error)

	// The paths a write changes, whether it removes them with everything inside,
	// whether its If header is tagged and the tokens it submits, set by forRequest.
	src, dst               string
	removesSrc, removesDst bool
	tagged                 bool
	submitted              []webdav.Condition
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
	}
}

// forRequest returns l for one request.
func (l *lockSystem) forRequest(r *http.Request, req *request) *lockSystem {
	scoped := *l
	switch r.Method {
	case "PUT", "PATCH", "MKCOL", "PROPPATCH":
		scoped.src = req.path
	case "DELETE":
		scoped.src, scoped.removesSrc = req.path, true
	case "MOVE":
		// Upstream replaces an existing destination only when Overwrite is T for a
		// MOVE, and unless it is F for a COPY.
		scoped.src, scoped.dst = req.path, req.destination
		scoped.removesSrc, scoped.removesDst = true, r.Header.Get("Overwrite") == "T"
	case "COPY":
		scoped.dst, scoped.removesDst = req.destination, r.Header.Get("Overwrite") != "F"
	default:
		return l
	}
	// Upstream reads an If header as tagged lists when it starts with one.
	scoped.tagged = strings.HasPrefix(strings.TrimSpace(r.Header.Get("If")), "<")
	// A token anywhere in the If header is submitted, RFC 4918, section 10.4.1.
	lists, _ := parsePartialIfHeader(r.Header.Get("If"))
	for _, list := range lists {
		scoped.submitted = append(scoped.submitted, list.conditions...)
	}
	return &scoped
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

	// The written paths may take a token from any list.
	conditions = l.unwrap(l.submitted)

	// Removing a folder also needs the token of each lock inside it.
	if l.removesSrc && l.store.lockedInside(now, src, conditions) || l.removesDst && l.store.lockedInside(now, dst, conditions) {
		return nil, webdav.ErrConfirmationFailed
	}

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
			token, err = l.store.create(now, "", webdav.LockDetails{Root: name, Duration: -1, ZeroDepth: true})
			release = func() { _ = l.store.unlock(now, token) }
		}
		if err != nil {
			releaseAll()
			return nil, webdav.ErrConfirmationFailed
		}
		releases = append(releases, release)
	}
	return releaseAll, nil
}

// Refresh answers a token of another user as one that does not exist.
func (l *lockSystem) Refresh(now time.Time, token string, duration time.Duration) (webdav.LockDetails, error) {
	raw, ok := l.store.verify(l.owner, token)
	if !ok {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}
	return l.store.refresh(now, raw, duration)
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

	// A temporary lock on what the request removes also covers what is inside,
	// which upstream leaves out.
	if details.Duration < 0 && (l.removesSrc && cleanName(name) == cleanName(l.src) || l.removesDst && cleanName(name) == cleanName(l.dst)) {
		details.ZeroDepth = false
	}

	raw, err := l.store.create(now, cleanName(name), details)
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
	return l.store.unlock(now, raw)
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
