package lib

import (
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/webdav"
)

var _ webdav.LockSystem = &lockSystem{}

// lockSystem wraps a [webdav.LockSystem], mapping virtual request names to the
// real backing paths via resolve. This allows reusing the same
// [webdav.LockSystem] for multiple users with different base directories,
// meaning we can correctly lock the files across different users.
// Names are folded on every disk, so all users derive the same one per file.
type lockSystem struct {
	webdav.LockSystem
	resolve   func(name string) (string, error)
	unresolve func(root string) string

	// The paths a MOVE renames, set by forRequest.
	src, dst string
}

// newLockSystem returns a lockSystem for a single-directory user, resolving
// names relative to directory.
func newLockSystem(ls webdav.LockSystem, directory string) *lockSystem {
	return &lockSystem{
		LockSystem: ls,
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
func newMultiDirLockSystem(ls webdav.LockSystem, mounts DirectoryMounts) *lockSystem {
	return &lockSystem{
		LockSystem: ls,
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
	if r.Method != "MOVE" {
		return l
	}
	scoped := *l
	scoped.src, scoped.dst = req.path, req.destination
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

func (l *lockSystem) Confirm(now time.Time, name0, name1 string, conditions ...webdav.Condition) (release func(), err error) {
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
	details, err := l.LockSystem.Refresh(now, token, duration)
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
	if details.Duration < 0 && l.dst != "" && cleanName(name) == cleanName(l.dst) {
		if src, err := l.resolve(l.src); err == nil && src == details.Root {
			return "", nil
		}
	}

	return l.LockSystem.Create(now, details)
}
