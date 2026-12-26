package lib

import (
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/webdav"
)

func TestLockSystemRootLockProtectsDescendants(t *testing.T) {
	t.Parallel()

	locks := newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directory: filepath.Join(t.TempDir(), "nested")}, "")
	now := time.Now()

	token, err := locks.Create(now, webdav.LockDetails{
		Root:     "/",
		Duration: time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, locks.Unlock(time.Now(), token))
	})

	_, err = locks.Create(now, webdav.LockDetails{
		Root:      "/child.txt",
		Duration:  time.Minute,
		ZeroDepth: true,
	})
	require.ErrorIs(t, err, webdav.ErrLocked)
}

func TestLockSystemSharesLocksAcrossNestedUserDirectories(t *testing.T) {
	t.Parallel()

	shared := newLockStore(webdav.NewMemLS())
	parentDirectory := t.TempDir()
	childDirectory := filepath.Join(parentDirectory, "child")
	parent := newLockSystem(shared, UserPermissions{Directory: parentDirectory}, "")
	child := newLockSystem(shared, UserPermissions{Directory: childDirectory}, "")
	now := time.Now()

	token, err := parent.Create(now, webdav.LockDetails{
		Root:     "/",
		Duration: time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, parent.Unlock(time.Now(), token))
	})

	_, err = child.Create(now, webdav.LockDetails{
		Root:      "/file.txt",
		Duration:  time.Minute,
		ZeroDepth: true,
	})
	require.ErrorIs(t, err, webdav.ErrLocked)

	// The lock key is slash-separated on every platform, so the child's file
	// nests under the parent's root lock rather than diverging on Windows.
	key, err := child.resolve("/file.txt")
	require.NoError(t, err)
	require.Equal(t, foldPath(path.Join(filepath.ToSlash(childDirectory), "file.txt")), key)
}

func TestMultiDirLockSystemUsesSlashSeparatedKeys(t *testing.T) {
	t.Parallel()

	mounts := DirectoryMounts{{Name: "docs", Path: filepath.Join(t.TempDir(), "docs")}}
	locks := newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directories: mounts, useDirectories: true}, "")

	key, err := locks.resolve("/docs/report.txt")
	require.NoError(t, err)
	require.Equal(t, foldPath(path.Join(filepath.ToSlash(mounts[0].Path), "report.txt")), key)
}

func TestLockSystemRefreshReportsRequestPath(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	now := time.Now()

	for name, locks := range map[string]*lockSystem{
		"/a.txt":      newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directory: dir}, ""),
		"/docs/a.txt": newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directories: DirectoryMounts{{Name: "docs", Path: dir}}, useDirectories: true}, ""),
	} {
		token, err := locks.Create(now, webdav.LockDetails{Root: name, Duration: time.Minute})
		require.NoError(t, err)

		details, err := locks.Refresh(now, token, time.Minute)
		require.NoError(t, err)
		require.Equal(t, name, details.Root)
	}
}

func TestLockSystemFoldsNames(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "DataDir")
	now := time.Now()

	t.Run("case and normal form share a lock", func(t *testing.T) {
		t.Parallel()

		locks := newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directory: dir}, "")

		token, err := locks.Create(now, webdav.LockDetails{Root: "/Doc.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/doc.txt", Duration: time.Minute, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)

		details, err := locks.Refresh(now, token, time.Minute)
		require.NoError(t, err)
		require.Equal(t, "/Doc.txt", details.Root)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/caf\u00e9.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/cafe\u0301.txt", Duration: time.Minute, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)
	})

	t.Run("multi dir keeps the mount name", func(t *testing.T) {
		t.Parallel()

		locks := newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directories: DirectoryMounts{{Name: "Docs", Path: dir}}, useDirectories: true}, "")

		token, err := locks.Create(now, webdav.LockDetails{Root: "/Docs/Report.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/Docs/report.txt", Duration: time.Minute, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)

		details, err := locks.Refresh(now, token, time.Minute)
		require.NoError(t, err)
		require.Equal(t, "/Docs/Report.txt", details.Root)
	})

	// One user's root holds another's mount, which may be missing at startup.
	t.Run("users of different roots share a lock", func(t *testing.T) {
		t.Parallel()

		shared := newLockStore(webdav.NewMemLS())
		parent := newLockSystem(shared, UserPermissions{Directory: dir}, "alice")
		child := newLockSystem(shared, UserPermissions{Directories: DirectoryMounts{{Name: "sub", Path: filepath.Join(dir, "Sub")}}, useDirectories: true}, "bob")

		_, err := parent.Create(now, webdav.LockDetails{Root: "/Sub/Report.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = child.Create(now, webdav.LockDetails{Root: "/sub/REPORT.txt", Duration: -1, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)
	})
}

func TestLockSystemTokenOwnership(t *testing.T) {
	t.Parallel()

	store := newLockStore(webdav.NewMemLS())
	dir := t.TempDir()
	alice := newLockSystem(store, UserPermissions{Directory: dir}, "alice")
	bob := newLockSystem(store, UserPermissions{Directory: dir}, "bob")
	anon := newLockSystem(store, UserPermissions{Directory: dir}, "")
	now := time.Now()

	token, err := alice.Create(now, webdav.LockDetails{Root: "/file.txt", Duration: time.Minute, ZeroDepth: true})
	require.NoError(t, err)

	for _, other := range []*lockSystem{bob, anon} {
		_, err = other.Confirm(now, "/file.txt", "", webdav.Condition{Token: token})
		require.ErrorIs(t, err, webdav.ErrConfirmationFailed)

		_, err = other.Refresh(now, token, time.Minute)
		require.ErrorIs(t, err, webdav.ErrNoSuchLock)

		require.ErrorIs(t, other.Unlock(now, token), webdav.ErrNoSuchLock)
	}

	// [webdav.NewMemLS] ignores Not, so a negated token must not count as submitted.
	_, err = alice.Confirm(now, "/file.txt", "", webdav.Condition{Not: true, Token: token})
	require.ErrorIs(t, err, webdav.ErrConfirmationFailed)

	// The underlying token, without a signature, names no lock.
	raw, ok := store.verify("alice", token)
	require.True(t, ok)
	require.ErrorIs(t, bob.Unlock(now, raw), webdav.ErrNoSuchLock)

	release, err := alice.Confirm(now, "/file.txt", "", webdav.Condition{Token: token})
	require.NoError(t, err)
	release()

	_, err = alice.Refresh(now, token, time.Minute)
	require.NoError(t, err)

	require.NoError(t, alice.Unlock(now, token))
}

func TestLockSystemConfirmsWrittenNames(t *testing.T) {
	t.Parallel()

	ls := newLockSystem(newLockStore(webdav.NewMemLS()), UserPermissions{Directory: t.TempDir()}, "alice")
	now := time.Now()
	move := func(src, dst string) *lockSystem {
		scoped := *ls
		scoped.src, scoped.dst, scoped.tagged = src, dst, true
		return &scoped
	}

	token, err := ls.Create(now, webdav.LockDetails{Root: "/d", Duration: time.Minute})
	require.NoError(t, err)
	cond := webdav.Condition{Token: token}
	ls.submitted = []webdav.Condition{cond}

	// One lock covering both ends is held once.
	release, err := move("/d/a", "/d/b").Confirm(now, "/d", "/d/b", cond)
	require.NoError(t, err)
	release()

	// Ends that fold to one name take one temporary lock, gone after release.
	release, err = move("/readme.md", "/README.md").Confirm(now, "/d", "/README.md", cond)
	require.NoError(t, err)
	release()

	_, err = ls.Create(now, webdav.LockDetails{Root: "/readme.md", Duration: time.Minute, ZeroDepth: true})
	require.NoError(t, err)
}

func TestLockSystemExpiredDescendantDoesNotBlockFolder(t *testing.T) {
	t.Parallel()

	store := newLockStore(webdav.NewMemLS())
	locks := newLockSystem(store, UserPermissions{Directory: t.TempDir()}, "alice")
	now := time.Now()

	token, err := locks.Create(now, webdav.LockDetails{Root: "/d/f.txt", Duration: time.Second, ZeroDepth: true})
	require.NoError(t, err)

	d, err := locks.resolve("/d")
	require.NoError(t, err)
	require.True(t, store.lockedInside(now, d, nil))
	require.False(t, store.lockedInside(now.Add(2*time.Second), d, nil))

	raw, ok := store.verify("alice", token)
	require.True(t, ok)
	require.False(t, store.lockedInside(now, d, []webdav.Condition{{Token: raw}}))

	_, err = locks.Refresh(now, token, time.Minute)
	require.NoError(t, err)
	require.True(t, store.lockedInside(now.Add(2*time.Second), d, nil))
}
