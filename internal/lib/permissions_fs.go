package lib

import (
	"context"
	"errors"
	"os"
	"path"

	"golang.org/x/net/webdav"
)

var _ webdav.FileSystem = permissionsFS{}

// permissionsFS wraps a [webdav.FileSystem] so directory listings only report
// entries the user may read. PROPFIND and COPY reach descendants by enumerating
// through the file system, so rules have to be applied as those listings are produced.
//
// The wrapped file system is a named field rather than an embedded one on
// purpose. allowedThroughout has to read unfiltered listings, and a promoted
// OpenFile would make walking the filtered view by accident a one-character
// change that authorizes everything without failing any obvious way.
type permissionsFS struct {
	fs    webdav.FileSystem
	perms UserPermissions
}

func (f permissionsFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	return f.fs.Mkdir(ctx, name, perm)
}

func (f permissionsFS) RemoveAll(ctx context.Context, name string) error {
	return f.fs.RemoveAll(ctx, name)
}

func (f permissionsFS) Rename(ctx context.Context, oldName, newName string) error {
	return f.fs.Rename(ctx, oldName, newName)
}

func (f permissionsFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	return f.fs.Stat(ctx, name)
}

func (f permissionsFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	file, err := f.fs.OpenFile(ctx, name, flag, perm)
	if err != nil {
		return nil, err
	}

	// The handler strips its prefix first, which for the default prefix "/" also
	// drops the leading slash. Rules are written with one.
	return &permissionsFile{File: file, name: cleanPath(name), perms: f.perms}, nil
}

type permissionsFile struct {
	webdav.File
	name  string
	perms UserPermissions
}

// Readdir may return a short batch for a positive count, which no caller passes.
func (f *permissionsFile) Readdir(count int) ([]os.FileInfo, error) {
	fis, err := f.File.Readdir(count)
	return f.readable(fis), err
}

// readable returns the entries whose path the user is allowed to read.
func (f *permissionsFile) readable(fis []os.FileInfo) []os.FileInfo {
	allowed := make([]os.FileInfo, 0, len(fis))

	for _, fi := range fis {
		if f.perms.allowedAt(path.Join(f.name, fi.Name()), func(p Permissions) bool {
			return p.Read
		}) {
			allowed = append(allowed, fi)
		}
	}

	return allowed
}

// errDenied is the error of a check a rule refuses.
var errDenied = errors.New("denied by a rule")

// allowedThroughout returns [errDenied] unless check holds for every descendant
// of name and, with dst set, each may be created at the same place under dst.
// Rename and RemoveAll act on a subtree in one call without consulting the file
// system per descendant, so MOVE and DELETE need this before dispatching.
//
// It reads f.fs directly rather than the [permissionsFS] view: the latter omits
// the very entries this needs to refuse on.
func (f permissionsFS) allowedThroughout(ctx context.Context, name, dst string, check func(Permissions) bool) error {
	return walkAllowed(ctx, f.fs, f.perms, name, dst, false, func(name, at string) bool {
		return f.perms.allowedAt(name, check) && (dst == "" || f.perms.allowedAt(at, canCreate))
	})
}

// creatableThroughout returns [errDenied] unless every descendant of src that a
// COPY carries over may be created at the same place under dst. It reads the
// [permissionsFS] view, since a copy leaves behind the entries it omits, and
// follows links, since a copy does.
func (f permissionsFS) creatableThroughout(ctx context.Context, src, dst string) error {
	return walkAllowed(ctx, f, f.perms, src, dst, true, func(_, at string) bool {
		return f.perms.allowedAt(at, canCreate)
	})
}

func canCreate(p Permissions) bool { return p.Create }

// walkAllowed returns [errDenied] unless allowed holds for every descendant of
// name in fs, given its path and the same path under at. Link loops end in ELOOP.
func walkAllowed(ctx context.Context, fs webdav.FileSystem, perms UserPermissions, name, at string, follow bool, allowed func(name, at string) bool) error {
	// Without rules, every descendant resolves to the same permissions as name.
	if len(perms.Rules) == 0 && allowed(name, at) {
		return nil
	}

	info, err := fs.Stat(ctx, name)
	if os.IsNotExist(err) {
		// Nothing to walk; the request fails later on its own terms.
		return nil
	} else if err != nil || !info.IsDir() {
		return err
	}

	file, err := fs.OpenFile(ctx, name, os.O_RDONLY, 0)
	if err != nil {
		return err
	}

	entries, err := file.Readdir(-1)
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}

	for _, entry := range entries {
		child, childAt := path.Join(name, entry.Name()), path.Join(at, entry.Name())

		if !allowed(child, childAt) {
			return errDenied
		}

		if entry.IsDir() || follow && entry.Mode()&os.ModeSymlink != 0 {
			if err := walkAllowed(ctx, fs, perms, child, childAt, follow, allowed); err != nil {
				return err
			}
		}
	}

	return nil
}
