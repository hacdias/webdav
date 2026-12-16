package lib

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"
)

var _ webdav.LockSystem = &lockSystem{}

const lockTokenPrefix = "urn:webdav:"

// lockMeta records a lock's resolved root, depth, expiry, and held state so
// collection operations can detect locked descendants even when a zero-depth
// lock on the collection itself is confirmed.
type lockMeta struct {
	root      string
	zeroDepth bool
	expiry    time.Time
	held      bool
}

// lockStore wraps a shared [webdav.LockSystem] across all users, binding every
// issued lock token to its creating principal via a per-server HMAC and
// tracking active lock metadata for descendant checks.
//
// All mutations acquire mu before calling into ls so s.locks stays synchronized
// with ls (ls never calls back into lockStore).
type lockStore struct {
	ls    webdav.LockSystem
	key   [32]byte
	mu    sync.Mutex
	locks map[string]lockMeta
}

func newLockStore(ls webdav.LockSystem) *lockStore {
	s := &lockStore{
		ls:    ls,
		locks: make(map[string]lockMeta),
	}
	_, _ = rand.Read(s.key[:])
	return s
}

func (s *lockStore) signToken(owner, rawToken string) string {
	mac := s.tokenMAC(owner, rawToken)
	return lockTokenPrefix + rawToken + ":" + base64.RawURLEncoding.EncodeToString(mac)
}

func (s *lockStore) verifyToken(owner, token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, lockTokenPrefix)
	if !ok {
		return "", false
	}
	sep := strings.LastIndexByte(rest, ':')
	if sep <= 0 {
		return "", false
	}
	rawToken, sig := rest[:sep], rest[sep+1:]
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return "", false
	}
	want := s.tokenMAC(owner, rawToken)
	if !hmac.Equal(got, want) {
		return "", false
	}
	return rawToken, true
}

func (s *lockStore) tokenMAC(owner, rawToken string) []byte {
	h := hmac.New(sha256.New, s.key[:])
	_, _ = h.Write([]byte(owner))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rawToken))
	return h.Sum(nil)[:16]
}

func expiryFor(now time.Time, duration time.Duration) time.Time {
	if duration < 0 {
		return time.Time{}
	}
	return now.Add(duration)
}

func cleanLockRoot(name string) string {
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return path.Clean(name)
}

func lockCoversPath(meta lockMeta, target string) bool {
	if target == meta.root {
		return true
	}
	if meta.zeroDepth {
		return false
	}
	return meta.root == "/" || strings.HasPrefix(target, meta.root+"/")
}

func (s *lockStore) pruneExpiredLocked(now time.Time) {
	for tok, meta := range s.locks {
		if !meta.held && !meta.expiry.IsZero() && !now.Before(meta.expiry) {
			delete(s.locks, tok)
		}
	}
}

func (s *lockStore) hasUnconfirmedDescendantLocked(now time.Time, root string, confirmed map[string]struct{}) bool {
	root = cleanLockRoot(root)
	prefix := root + "/"
	if root == "/" {
		prefix = "/"
	}
	s.pruneExpiredLocked(now)
	for tok, meta := range s.locks {
		if _, ok := confirmed[tok]; ok {
			continue
		}
		if meta.root != root && strings.HasPrefix(meta.root, prefix) {
			return true
		}
	}
	return false
}

func (s *lockStore) create(now time.Time, details webdav.LockDetails) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rawToken, err := s.ls.Create(now, details)
	if err != nil {
		return "", err
	}
	s.pruneExpiredLocked(now)
	s.locks[rawToken] = lockMeta{
		root:      cleanLockRoot(details.Root),
		zeroDepth: details.ZeroDepth,
		expiry:    expiryFor(now, details.Duration),
	}
	return rawToken, nil
}

// createTempFolderLock atomically acquires a temporary lock on root for a
// full-depth folder operation: either a full-depth lock (when nothing under
// root is locked), or a zero-depth lock when every locked descendant under
// root is already in confirmed.
func (s *lockStore) createTempFolderLock(now time.Time, root string, confirmed map[string]struct{}) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	fullDetails := webdav.LockDetails{Root: root, Duration: -1, ZeroDepth: false}
	rawToken, err := s.ls.Create(now, fullDetails)
	if err == nil {
		s.pruneExpiredLocked(now)
		s.locks[rawToken] = lockMeta{
			root:      cleanLockRoot(root),
			zeroDepth: false,
		}
		return rawToken, nil
	}
	if !errors.Is(err, webdav.ErrLocked) || len(confirmed) == 0 {
		return "", err
	}
	if s.hasUnconfirmedDescendantLocked(now, root, confirmed) {
		return "", webdav.ErrLocked
	}

	zeroDetails := webdav.LockDetails{Root: root, Duration: -1, ZeroDepth: true}
	rawToken, err = s.ls.Create(now, zeroDetails)
	if err != nil {
		return "", err
	}
	s.locks[rawToken] = lockMeta{
		root:      cleanLockRoot(root),
		zeroDepth: true,
	}
	return rawToken, nil
}

func (s *lockStore) refresh(now time.Time, rawToken string, duration time.Duration) (webdav.LockDetails, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	details, err := s.ls.Refresh(now, rawToken, duration)
	s.pruneExpiredLocked(now)
	if err == nil {
		if meta, ok := s.locks[rawToken]; ok {
			meta.expiry = expiryFor(now, duration)
			s.locks[rawToken] = meta
		}
	} else if errors.Is(err, webdav.ErrNoSuchLock) {
		delete(s.locks, rawToken)
	}
	return details, err
}

func (s *lockStore) unlock(now time.Time, rawToken string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.ls.Unlock(now, rawToken)
	if err == nil || errors.Is(err, webdav.ErrNoSuchLock) {
		delete(s.locks, rawToken)
	}
	return err
}

// confirmSingle confirms one of conditions against target, returning the
// matched raw token and a release function that also clears held tracking.
func (s *lockStore) confirmSingle(now time.Time, target string, conditions []webdav.Condition) (string, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, c := range conditions {
		if c.Not || c.Token == "" {
			continue
		}
		release, err := s.ls.Confirm(now, target, "", c)
		if errors.Is(err, webdav.ErrConfirmationFailed) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		rawToken := c.Token
		if meta, ok := s.locks[rawToken]; ok {
			meta.held = true
			s.locks[rawToken] = meta
		}
		return rawToken, func() {
			s.mu.Lock()
			release()
			if meta, ok := s.locks[rawToken]; ok {
				meta.held = false
				s.locks[rawToken] = meta
			}
			s.mu.Unlock()
		}, nil
	}
	return "", nil, webdav.ErrConfirmationFailed
}

// anyCovers reports whether any raw token in tokens covers target.
func (s *lockStore) anyCovers(now time.Time, target string, tokens map[string]struct{}) bool {
	if len(tokens) == 0 {
		return false
	}
	target = cleanLockRoot(target)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	for tok := range tokens {
		if meta, ok := s.locks[tok]; ok && lockCoversPath(meta, target) {
			return true
		}
	}
	return false
}

// hasUnconfirmedDescendant reports whether any active lock strictly below root
// is not in confirmed.
func (s *lockStore) hasUnconfirmedDescendant(now time.Time, root string, confirmed map[string]struct{}) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasUnconfirmedDescendantLocked(now, root, confirmed)
}

// lockSystem wraps a shared [lockStore] for one user, mapping virtual request
// names to the real backing paths via resolve (folding case and Unicode normal
// form where the backing disk is case-insensitive) and binding tokens to owner.
type lockSystem struct {
	store     *lockStore
	owner     string
	resolve   func(name string) (string, error)
	unresolve func(root string) string

	// Per-request write scope set by forRequest before dispatching a write.
	reqSrc       string
	reqDst       string
	fullDepthSrc bool
	fullDepthDst bool
	ifTagged     bool
}

// newLockSystem returns a lockSystem for a single-directory user, resolving
// names relative to directory.
func newLockSystem(store *lockStore, directory, owner string, caseInsensitive bool) *lockSystem {
	return &lockSystem{
		store: store,
		owner: owner,
		resolve: func(name string) (string, error) {
			// Lock names share a slash-separated namespace across users, even
			// on Windows where filepath.Join would emit backslashes and break
			// descendant-lock matching in the underlying LockSystem. The name is
			// cleaned as [webdav.Dir] cleans it, or dot segments climb above directory.
			resolved := path.Join(filepath.ToSlash(directory), cleanName(name))
			if caseInsensitive {
				resolved = foldPath(resolved)
			}
			return resolved, nil
		},
		unresolve: func(root string) string {
			base := filepath.ToSlash(directory)
			if caseInsensitive {
				base = foldPath(base)
			}
			if name, ok := trimDir(root, base); ok {
				return name
			}
			return "/"
		},
	}
}

// newMultiDirLockSystem returns a lockSystem for a multi-directory user,
// resolving names against the real backing path of each mount.
func newMultiDirLockSystem(store *lockStore, mounts DirectoryMounts, owner string, caseInsensitive bool) *lockSystem {
	folded := make([]bool, len(mounts))
	if caseInsensitive {
		anyProbed := false
		for i, mount := range mounts {
			if caseInsensitiveFS(mount.Path) {
				folded[i] = true
				anyProbed = true
			}
		}
		if !anyProbed {
			for i := range folded {
				folded[i] = true
			}
		}
	}

	foldByMount := make(map[string]bool, len(mounts))
	for i, mount := range mounts {
		foldByMount[mount.Name] = folded[i]
	}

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
			resolved := filepath.ToSlash(mount.filePath(rest))
			if foldByMount[mount.Name] {
				resolved = foldPath(resolved)
			}
			return resolved, nil
		},
		unresolve: func(root string) string {
			for i, mount := range mounts {
				base := filepath.ToSlash(mount.Path)
				if folded[i] {
					base = foldPath(base)
				}
				if name, ok := trimDir(root, base); ok {
					return path.Join("/", mount.Name, name)
				}
			}
			return "/"
		},
	}
}

// forRequest returns a per-request copy of l scoped to the write targets of r.
// Non-write methods reuse l unchanged.
func (l *lockSystem) forRequest(r *http.Request, req *request, dstIsDir bool) *lockSystem {
	var scoped lockSystem
	switch r.Method {
	case "PUT", "PATCH", "MKCOL", "PROPPATCH":
		scoped = *l
		scoped.reqSrc = req.path
	case "DELETE":
		scoped = *l
		scoped.reqSrc = req.path
		scoped.fullDepthSrc = true
	case "MOVE":
		scoped = *l
		scoped.reqSrc = req.path
		scoped.fullDepthSrc = true
		scoped.reqDst = req.destination
		scoped.fullDepthDst = dstIsDir && r.Header.Get("Overwrite") == "T"
	case "COPY":
		scoped = *l
		scoped.reqDst = req.destination
		scoped.fullDepthDst = dstIsDir && r.Header.Get("Overwrite") != "F"
	default:
		return l
	}
	scoped.ifTagged = strings.HasPrefix(strings.TrimSpace(r.Header.Get("If")), "<")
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

func (l *lockSystem) needsFullDepth(resolved string) bool {
	target := cleanLockRoot(resolved)
	if l.fullDepthSrc && l.reqSrc != "" {
		if src, err := l.resolve(l.reqSrc); err == nil && cleanLockRoot(src) == target {
			return true
		}
	}
	if l.fullDepthDst && l.reqDst != "" {
		if dst, err := l.resolve(l.reqDst); err == nil && cleanLockRoot(dst) == target {
			return true
		}
	}
	return false
}

func (l *lockSystem) unwrapConditions(conditions []webdav.Condition) []webdav.Condition {
	unwrapped := make([]webdav.Condition, len(conditions))
	for i, c := range conditions {
		unwrapped[i] = c
		if c.Token != "" {
			if raw, ok := l.store.verifyToken(l.owner, c.Token); ok {
				unwrapped[i].Token = raw
			} else {
				unwrapped[i].Token = ""
			}
		}
	}
	return unwrapped
}

func (l *lockSystem) Confirm(now time.Time, name0, name1 string, conditions ...webdav.Condition) (release func(), err error) {
	// Upstream webdav.Handler.stripPrefix strips a tagged root URL (e.g.
	// <http://host/> when Prefix is "/", or <http://host/dav> when Prefix is
	// "/dav") to "". Restore "/" so tagged root conditions are still checked
	// against the root rather than skipped or confused with name1.
	if l.ifTagged && name0 == "" {
		name0 = "/"
	}

	if name0 != "" {
		name0, err = l.resolve(name0)
		if err != nil {
			return nil, err
		}
		name0 = cleanLockRoot(name0)
	}

	if name1 != "" {
		name1, err = l.resolve(name1)
		if err != nil {
			return nil, err
		}
		name1 = cleanLockRoot(name1)
	}

	unwrapped := l.unwrapConditions(conditions)

	if l.reqSrc != "" || l.reqDst != "" {
		return l.confirmWrite(now, name0, name1, unwrapped)
	}

	return l.confirmDirect(now, name0, name1, unwrapped)
}

func (l *lockSystem) confirmDirect(now time.Time, name0, name1 string, unwrapped []webdav.Condition) (func(), error) {
	var releases []func()
	rollback := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}

	confirmed := make(map[string]struct{})
	if name0 != "" {
		tok, rel, err := l.store.confirmSingle(now, name0, unwrapped)
		if err != nil {
			return nil, err
		}
		releases = append(releases, rel)
		confirmed[tok] = struct{}{}
	}

	if name1 != "" && !l.store.anyCovers(now, name1, confirmed) {
		tok, rel, err := l.store.confirmSingle(now, name1, unwrapped)
		if err == nil {
			releases = append(releases, rel)
			confirmed[tok] = struct{}{}
		} else if errors.Is(err, webdav.ErrConfirmationFailed) && name0 != "" {
			// A MOVE may only submit the source's token: hold an unlocked destination
			// as [webdav.Handler] does without an If header.
			tmpToken, createErr := l.store.create(now, webdav.LockDetails{Root: name1, Duration: -1, ZeroDepth: true})
			if createErr != nil {
				rollback()
				return nil, webdav.ErrConfirmationFailed
			}
			releases = append(releases, func() {
				_ = l.store.unlock(now, tmpToken)
			})
		} else {
			rollback()
			return nil, err
		}
	}

	return rollback, nil
}

// confirmWrite enforces both the If-header condition on name0/name1 and lock
// coverage on the actual write targets (reqSrc, reqDst), including full-depth
// descendant checks for folder DELETE/MOVE and collection overwrites.
func (l *lockSystem) confirmWrite(now time.Time, name0, name1 string, unwrapped []webdav.Condition) (func(), error) {
	var releases []func()
	rollback := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}

	confirmed := make(map[string]struct{})

	// First confirm the If-header's own target so an unsatisfied condition
	// fails with 412 even when the request's write target is unlocked.
	ifTarget := name0
	if ifTarget == "" {
		ifTarget = name1
	}
	if ifTarget != "" {
		tok, rel, err := l.store.confirmSingle(now, ifTarget, unwrapped)
		if err != nil {
			return nil, err
		}
		releases = append(releases, rel)
		confirmed[tok] = struct{}{}
	}

	type writeTarget struct {
		path      string
		fullDepth bool
	}
	var targets []writeTarget
	if l.reqSrc != "" {
		src, err := l.resolve(l.reqSrc)
		if err != nil {
			rollback()
			return nil, err
		}
		targets = append(targets, writeTarget{path: cleanLockRoot(src), fullDepth: l.fullDepthSrc})
	}
	if l.reqDst != "" {
		dst, err := l.resolve(l.reqDst)
		if err != nil {
			rollback()
			return nil, err
		}
		resolvedDst := cleanLockRoot(dst)
		if len(targets) == 0 || targets[0].path != resolvedDst {
			targets = append(targets, writeTarget{path: resolvedDst, fullDepth: l.fullDepthDst})
		} else if l.fullDepthDst {
			targets[0].fullDepth = true
		}
	}

	for _, t := range targets {
		if l.store.anyCovers(now, t.path, confirmed) {
			if t.fullDepth && l.store.hasUnconfirmedDescendant(now, t.path, confirmed) {
				rollback()
				return nil, webdav.ErrConfirmationFailed
			}
			continue
		}

		tok, rel, err := l.store.confirmSingle(now, t.path, unwrapped)
		if err == nil {
			releases = append(releases, rel)
			confirmed[tok] = struct{}{}
			if t.fullDepth && l.store.hasUnconfirmedDescendant(now, t.path, confirmed) {
				rollback()
				return nil, webdav.ErrConfirmationFailed
			}
			continue
		}
		if !errors.Is(err, webdav.ErrConfirmationFailed) {
			rollback()
			return nil, err
		}

		// The target itself was not covered by the submitted tokens: it must be
		// unlocked (including all descendants when fullDepth is required).
		if t.path == ifTarget {
			rollback()
			return nil, webdav.ErrConfirmationFailed
		}

		var (
			tmpToken  string
			createErr error
		)
		if t.fullDepth {
			tmpToken, createErr = l.store.createTempFolderLock(now, t.path, confirmed)
		} else {
			tmpToken, createErr = l.store.create(now, webdav.LockDetails{
				Root:      t.path,
				Duration:  -1,
				ZeroDepth: true,
			})
		}
		if createErr != nil {
			rollback()
			return nil, webdav.ErrConfirmationFailed
		}
		releases = append(releases, func() {
			_ = l.store.unlock(now, tmpToken)
		})
	}

	return rollback, nil
}

// Refresh maps the root back from the backing path, as [webdav.Handler] writes it into the response.
func (l *lockSystem) Refresh(now time.Time, token string, duration time.Duration) (webdav.LockDetails, error) {
	rawToken, ok := l.store.verifyToken(l.owner, token)
	if !ok {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}
	details, err := l.store.refresh(now, rawToken, duration)
	if err == nil {
		details.Root = l.unresolve(details.Root)
	}
	return details, err
}

func (l *lockSystem) Create(now time.Time, details webdav.LockDetails) (token string, err error) {
	resolved, err := l.resolve(details.Root)
	if err != nil {
		return "", err
	}
	details.Root = resolved

	if details.Duration < 0 && details.ZeroDepth && l.needsFullDepth(resolved) {
		details.ZeroDepth = false
	}

	rawToken, err := l.store.create(now, details)
	if err != nil {
		return "", err
	}
	return l.store.signToken(l.owner, rawToken), nil
}

func (l *lockSystem) Unlock(now time.Time, token string) error {
	rawToken, ok := l.store.verifyToken(l.owner, token)
	if !ok {
		return webdav.ErrNoSuchLock
	}
	return l.store.unlock(now, rawToken)
}
