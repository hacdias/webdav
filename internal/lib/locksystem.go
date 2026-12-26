package lib

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"
)

var _ webdav.LockSystem = &lockSystem{}

// lockSystem wraps a [webdav.LockSystem], mapping virtual request names to the
// real backing paths via resolve. This allows reusing the same
// [webdav.LockSystem] for multiple users with different base directories,
// meaning we can correctly lock the files across different users.
type lockSystem struct {
	webdav.LockSystem
	resolve   func(name string) (string, error)
	unresolve func(root string) string
	username  string
	owners    *lockOwners
}

// lockOwners ties every token to the user whose Create produced it. All users
// share one underlying [webdav.LockSystem] whose sequential tokens carry no
// owner, so another user with write access could otherwise unlock or write
// through a foreign lock. Entries of expired locks are only dropped when their
// owner unlocks again, so the map grows by one entry per lock ever created.
type lockOwners struct {
	mu     sync.Mutex
	owners map[string]string
}

func newLockOwners() *lockOwners {
	return &lockOwners{owners: map[string]string{}}
}

func (o *lockOwners) claim(token, username string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.owners[token] = username
}

func (o *lockOwners) forget(token string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.owners, token)
}

func (o *lockOwners) owner(token string) (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	username, ok := o.owners[token]
	return username, ok
}

// foldCache turns a resolved backing path into a lock key. An element folds
// when the directory holding it resolves names regardless of case, so every
// lockSystem sharing a [webdav.LockSystem] derives the same key for the same
// backing path, whichever configured root it was resolved from. Directories
// are probed once, and only an existing directory's answer is kept: a
// directory that does not exist yet may turn out either way.
type foldCache struct {
	mu   sync.Mutex
	dirs map[string]bool
}

func newFoldCache() *foldCache {
	return &foldCache{dirs: map[string]bool{}}
}

func (c *foldCache) insensitive(dir string) bool {
	c.mu.Lock()
	insensitive, ok := c.dirs[dir]
	c.mu.Unlock()
	if ok {
		return insensitive
	}

	insensitive = caseInsensitiveFS(dir)
	if _, err := os.Stat(dir); err == nil {
		c.mu.Lock()
		c.dirs[dir] = insensitive
		c.mu.Unlock()
	}
	return insensitive
}

// key returns the lock key for the slash-separated backing path p.
func (c *foldCache) key(p string) string {
	cur := filepath.Clean(filepath.FromSlash(p))
	var elements []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		name := filepath.Base(cur)
		if c.insensitive(parent) {
			name = foldPath(name)
		}
		elements = append(elements, name)
		cur = parent
	}

	for i, j := 0, len(elements)-1; i < j; i, j = i+1, j-1 {
		elements[i], elements[j] = elements[j], elements[i]
	}
	return filepath.ToSlash(filepath.Join(append([]string{cur}, elements...)...))
}

// newLockSystem returns a lockSystem for a single-directory user, resolving
// names relative to directory.
func newLockSystem(ls webdav.LockSystem, directory, username string, owners *lockOwners) *lockSystem {
	folds := newFoldCache()
	dir := filepath.ToSlash(directory)

	return &lockSystem{
		LockSystem: ls,
		username:   username,
		owners:     owners,
		resolve: func(name string) (string, error) {
			// Lock names share a slash-separated namespace across users, even
			// on Windows where filepath.Join would emit backslashes and break
			// descendant-lock matching in the underlying LockSystem. The name is
			// cleaned as [webdav.Dir] cleans it, or dot segments climb above directory.
			return folds.key(path.Join(dir, cleanName(name))), nil
		},
		unresolve: func(root string) string {
			// resolve stores the key folded, so a lock created as /Doc.txt
			// reports its folded name on a refresh.
			if name, ok := trimDir(root, folds.key(dir)); ok {
				return name
			}
			return "/"
		},
	}
}

// newMultiDirLockSystem returns a lockSystem for a multi-directory user,
// resolving names against the real backing path of each mount.
func newMultiDirLockSystem(ls webdav.LockSystem, mounts DirectoryMounts, username string, owners *lockOwners) *lockSystem {
	folds := newFoldCache()

	return &lockSystem{
		LockSystem: ls,
		username:   username,
		owners:     owners,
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
			return folds.key(filepath.ToSlash(mount.filePath(rest))), nil
		},
		unresolve: func(root string) string {
			for _, mount := range mounts {
				if name, ok := trimDir(root, folds.key(filepath.ToSlash(mount.Path))); ok {
					return path.Join("/", mount.Name, name)
				}
			}
			return "/"
		},
	}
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

// foreign reports whether token was created by another user. Tokens the
// registry does not know are answered by the underlying [webdav.LockSystem].
func (l *lockSystem) foreign(token string) bool {
	owner, ok := l.owners.owner(token)
	return ok && owner != l.username
}

func (l *lockSystem) Confirm(now time.Time, name0, name1 string, conditions ...webdav.Condition) (release func(), err error) {
	// A foreign token must not satisfy a condition, or its owner's lock could
	// be written through. Refusing as a failed list makes upstream try the
	// next one, so the request fails with 412 instead of bypassing the lock.
	for _, c := range conditions {
		if !c.Not && l.foreign(c.Token) {
			return nil, webdav.ErrConfirmationFailed
		}
	}

	if name0 != "" {
		name0, err = l.resolve(name0)
		if err != nil {
			return nil, err
		}
	}

	if name1 != "" {
		name1, err = l.resolve(name1)
		if err != nil {
			return nil, err
		}
	}

	release, err = l.LockSystem.Confirm(now, name0, name1, conditions...)
	if !errors.Is(err, webdav.ErrConfirmationFailed) || name0 == "" || name1 == "" {
		return release, err
	}

	// A MOVE may only submit the source's token: hold an unlocked destination
	// as [webdav.Handler] does without an If header.
	releaseSource, err := l.LockSystem.Confirm(now, name0, "", conditions...)
	if err != nil {
		return nil, err
	}

	token, err := l.LockSystem.Create(now, webdav.LockDetails{Root: name1, Duration: -1, ZeroDepth: true})
	if err != nil {
		releaseSource()
		return nil, webdav.ErrConfirmationFailed
	}
	// The hold is a lock like any other: claim it so another user cannot
	// unlock it or write through it while the request is in flight.
	l.owners.claim(token, l.username)

	return func() {
		_ = l.Unlock(now, token)
		releaseSource()
	}, nil
}

// Refresh maps the root back from the backing path, as [webdav.Handler] writes it into the response.
func (l *lockSystem) Refresh(now time.Time, token string, duration time.Duration) (webdav.LockDetails, error) {
	// Upstream answers 412 for [webdav.ErrNoSuchLock] on a refresh, which is
	// also what a lock another user created amounts to for this user.
	if l.foreign(token) {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}

	details, err := l.LockSystem.Refresh(now, token, duration)
	if err == nil {
		details.Root = l.unresolve(details.Root)
	}
	return details, err
}

func (l *lockSystem) Create(now time.Time, details webdav.LockDetails) (token string, err error) {
	details.Root, err = l.resolve(details.Root)
	if err != nil {
		return "", err
	}

	token, err = l.LockSystem.Create(now, details)
	if err == nil {
		l.owners.claim(token, l.username)
	}
	return token, err
}

func (l *lockSystem) Unlock(now time.Time, token string) error {
	// Upstream answers 403 for [webdav.ErrForbidden] on UNLOCK.
	if l.foreign(token) {
		return webdav.ErrForbidden
	}

	err := l.LockSystem.Unlock(now, token)
	// An expired lock answers ErrNoSuchLock, so its entry is dropped as well.
	if err == nil || errors.Is(err, webdav.ErrNoSuchLock) {
		l.owners.forget(token)
	}
	return err
}
