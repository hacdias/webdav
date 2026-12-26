package lib

import (
	"errors"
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

// newLockSystem returns a lockSystem for a single-directory user, resolving
// names relative to directory.
func newLockSystem(ls webdav.LockSystem, directory, username string, owners *lockOwners) *lockSystem {
	fold := foldFor(directory)

	return &lockSystem{
		LockSystem: ls,
		username:   username,
		owners:     owners,
		resolve: func(name string) (string, error) {
			// Lock names share a slash-separated namespace across users, even
			// on Windows where filepath.Join would emit backslashes and break
			// descendant-lock matching in the underlying LockSystem. The name is
			// cleaned as [webdav.Dir] cleans it, or dot segments climb above directory.
			return fold(path.Join(filepath.ToSlash(directory), cleanName(name))), nil
		},
		unresolve: func(root string) string {
			// Both sides fold, as resolve stored the root folded, so a lock
			// created as /Doc.txt reports its folded name on a refresh.
			if name, ok := trimDir(fold(root), fold(filepath.ToSlash(directory))); ok {
				return name
			}
			return "/"
		},
	}
}

// newMultiDirLockSystem returns a lockSystem for a multi-directory user,
// resolving names against the real backing path of each mount.
func newMultiDirLockSystem(ls webdav.LockSystem, mounts DirectoryMounts, username string, owners *lockOwners) *lockSystem {
	// Mounts may sit on volumes that differ in sensitivity, so each folds on
	// its own, probed once instead of on every request.
	folds := make(map[string]func(string) string, len(mounts))
	for _, mount := range mounts {
		folds[mount.Name] = foldFor(mount.Path)
	}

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
			// on Windows. The key folds whole, so users naming the same backing
			// directory by different spellings still share its locks.
			return folds[mount.Name](filepath.ToSlash(mount.filePath(rest))), nil
		},
		unresolve: func(root string) string {
			for _, mount := range mounts {
				fold := folds[mount.Name]
				if name, ok := trimDir(fold(root), fold(filepath.ToSlash(mount.Path))); ok {
					return path.Join("/", mount.Name, name)
				}
			}
			return "/"
		},
	}
}

// foldFor returns how names fold for a backing directory: foldPath when it
// resolves names regardless of case, otherwise identity.
func foldFor(dir string) func(string) string {
	if caseInsensitiveFS(dir) {
		return foldPath
	}
	return func(p string) string { return p }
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
