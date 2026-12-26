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

	locks := newLockSystem(webdav.NewMemLS(), filepath.Join(t.TempDir(), "nested"), "", newLockOwners())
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

	shared := webdav.NewMemLS()
	parentDirectory := t.TempDir()
	childDirectory := filepath.Join(parentDirectory, "child")
	parent := newLockSystem(shared, parentDirectory, "", newLockOwners())
	child := newLockSystem(shared, childDirectory, "", newLockOwners())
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
	// The key folds when the backing resolves names regardless of case.
	require.Equal(t, foldFor(childDirectory)(path.Join(filepath.ToSlash(childDirectory), "file.txt")), key)
}

func TestMultiDirLockSystemUsesSlashSeparatedKeys(t *testing.T) {
	t.Parallel()

	mounts := DirectoryMounts{{Name: "docs", Path: filepath.Join(t.TempDir(), "docs")}}
	locks := newMultiDirLockSystem(webdav.NewMemLS(), mounts, "", newLockOwners())

	key, err := locks.resolve("/docs/report.txt")
	require.NoError(t, err)
	require.Equal(t, foldFor(mounts[0].Path)(path.Join(filepath.ToSlash(mounts[0].Path), "report.txt")), key)
	require.NotContains(t, key, "\\")
}

func TestLockSystemRefreshReportsRequestPath(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	now := time.Now()

	for name, locks := range map[string]*lockSystem{
		"/a.txt":      newLockSystem(webdav.NewMemLS(), dir, "", newLockOwners()),
		"/docs/a.txt": newMultiDirLockSystem(webdav.NewMemLS(), DirectoryMounts{{Name: "docs", Path: dir}}, "", newLockOwners()),
	} {
		token, err := locks.Create(now, webdav.LockDetails{Root: name, Duration: time.Minute})
		require.NoError(t, err)

		details, err := locks.Refresh(now, token, time.Minute)
		require.NoError(t, err)
		require.Equal(t, name, details.Root)
	}

	_, ok := trimDir("/database/a.txt", "/data")
	require.False(t, ok)

	name, ok := trimDir("/a.txt", "/")
	require.True(t, ok)
	require.Equal(t, "/a.txt", name)

	// Upstream roots a Windows path the way it roots any other name.
	name, ok = trimDir("/C:/data/a.txt", "C:/data")
	require.True(t, ok)
	require.Equal(t, "/a.txt", name)
}

// insensitiveDirectory returns a directory whose names fold: the temp directory
// itself where the host file system is case-insensitive, otherwise one that does
// not exist yet, as its sensitivity cannot be told and folding stays safe.
func insensitiveDirectory(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	if !caseInsensitiveFS(dir) {
		dir = filepath.Join(dir, "data")
	}

	require.True(t, caseInsensitiveFS(dir))
	return dir
}

func TestLockSystemFoldsLockNames(t *testing.T) {
	t.Parallel()

	locks := newLockSystem(webdav.NewMemLS(), insensitiveDirectory(t), "", newLockOwners())
	now := time.Now()

	token, err := locks.Create(now, webdav.LockDetails{Root: "/Doc.txt", Duration: time.Minute})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, locks.Unlock(time.Now(), token))
	})

	// Where the file system serves both spellings as one file, both are under
	// the same lock.
	_, err = locks.Create(now, webdav.LockDetails{Root: "/doc.txt", Duration: time.Minute, ZeroDepth: true})
	require.ErrorIs(t, err, webdav.ErrLocked)

	release, err := locks.Confirm(now, "/doc.txt", "", webdav.Condition{Token: token})
	require.NoError(t, err)
	release()

	// The fold is what got stored, so a refresh reports the folded name.
	details, err := locks.Refresh(now, token, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "/doc.txt", details.Root)
}

func TestMultiDirLockSystemFoldsLockNamesPerMount(t *testing.T) {
	t.Parallel()

	mounts := DirectoryMounts{{Name: "docs", Path: insensitiveDirectory(t)}}
	locks := newMultiDirLockSystem(webdav.NewMemLS(), mounts, "", newLockOwners())
	now := time.Now()

	token, err := locks.Create(now, webdav.LockDetails{Root: "/docs/Doc.txt", Duration: time.Minute})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, locks.Unlock(time.Now(), token))
	})

	_, err = locks.Create(now, webdav.LockDetails{Root: "/docs/doc.txt", Duration: time.Minute, ZeroDepth: true})
	require.ErrorIs(t, err, webdav.ErrLocked)

	details, err := locks.Refresh(now, token, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "/docs/doc.txt", details.Root)
}

func TestLockSystemKeepsCaseOnSensitiveDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if caseInsensitiveFS(dir) {
		t.Skip("the host file system is case-insensitive")
	}

	locks := newLockSystem(webdav.NewMemLS(), dir, "", newLockOwners())
	now := time.Now()

	token, err := locks.Create(now, webdav.LockDetails{Root: "/Doc.txt", Duration: time.Minute})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, locks.Unlock(time.Now(), token))
	})

	// A different spelling names a different file, which stays lockable.
	_, err = locks.Create(now, webdav.LockDetails{Root: "/doc.txt", Duration: time.Minute, ZeroDepth: true})
	require.NoError(t, err)
}

func TestLockSystemTokenOwnership(t *testing.T) {
	t.Parallel()

	ls := webdav.NewMemLS()
	owners := newLockOwners()
	alice := newLockSystem(ls, t.TempDir(), "alice", owners)
	bob := newLockSystem(ls, t.TempDir(), "bob", owners)
	now := time.Now()

	token, err := alice.Create(now, webdav.LockDetails{Root: "/Doc.txt", Duration: time.Minute})
	require.NoError(t, err)

	// Another user cannot unlock the lock, ...
	require.ErrorIs(t, bob.Unlock(now, token), webdav.ErrForbidden)

	// ... refresh it, ...
	_, err = bob.Refresh(now, token, time.Minute)
	require.ErrorIs(t, err, webdav.ErrNoSuchLock)

	// ... or write through it.
	_, err = bob.Confirm(now, "/Doc.txt", "", webdav.Condition{Token: token})
	require.ErrorIs(t, err, webdav.ErrConfirmationFailed)

	// The owner's flows are unaffected.
	release, err := alice.Confirm(now, "/Doc.txt", "", webdav.Condition{Token: token})
	require.NoError(t, err)
	release()

	require.NoError(t, alice.Unlock(now, token))

	// Unlocking dropped the token, so it answers as upstream does afterwards.
	require.ErrorIs(t, alice.Unlock(now, token), webdav.ErrNoSuchLock)
}
