package lib

import (
	"os"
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

// expectedLockKey is the lock key the contract promises for name under dir:
// each element folds when the directory holding it resolves names regardless
// of case.
func expectedLockKey(dir, name string) string {
	return expectedLockPath(filepath.Join(dir, name))
}

func expectedLockPath(p string) string {
	cur := filepath.Clean(p)
	parent := filepath.Dir(cur)
	if parent == cur {
		return filepath.ToSlash(cur)
	}
	base := filepath.Base(cur)
	if caseInsensitiveFS(parent) {
		base = foldPath(base)
	}
	return filepath.ToSlash(filepath.Join(expectedLockPath(parent), base))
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
	require.Equal(t, expectedLockKey(childDirectory, "file.txt"), key)
}

func TestMultiDirLockSystemUsesSlashSeparatedKeys(t *testing.T) {
	t.Parallel()

	mounts := DirectoryMounts{{Name: "docs", Path: filepath.Join(t.TempDir(), "docs")}}
	locks := newMultiDirLockSystem(webdav.NewMemLS(), mounts, "", newLockOwners())

	key, err := locks.resolve("/docs/report.txt")
	require.NoError(t, err)
	require.Equal(t, expectedLockKey(mounts[0].Path, "report.txt"), key)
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

func TestLockSystemFoldsMissingDirectoryLikeItsParent(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	locks := newLockSystem(webdav.NewMemLS(), child, "", newLockOwners())

	key, err := locks.resolve("/file.txt")
	require.NoError(t, err)
	require.Equal(t, expectedLockKey(child, "file.txt"), key)
}

func TestLockSystemFoldsBackingPathIndependentlyOfRoot(t *testing.T) {
	t.Parallel()

	shared := webdav.NewMemLS()
	owners := newLockOwners()
	dir := t.TempDir()
	child := filepath.Join(dir, "child")

	// The same backing path is reached from a parent root and from its own
	// root, and one of them is not created until after the locks were built.
	fromParent := newLockSystem(shared, dir, "alice", owners)
	fromChild := newLockSystem(shared, child, "bob", owners)
	require.NoError(t, os.MkdirAll(filepath.Join(child, "sub"), 0o755))

	parentKey, err := fromParent.resolve("/child/sub/Doc.txt")
	require.NoError(t, err)
	childKey, err := fromChild.resolve("/sub/Doc.txt")
	require.NoError(t, err)
	require.Equal(t, parentKey, childKey)
}

func TestLockSystemClaimsFallbackHoldToken(t *testing.T) {
	t.Parallel()

	ls := webdav.NewMemLS()
	owners := newLockOwners()
	dir := t.TempDir()
	alice := newLockSystem(ls, dir, "alice", owners)
	bob := newLockSystem(ls, dir, "bob", owners)
	now := time.Now()

	token, err := alice.Create(now, webdav.LockDetails{Root: "/src.txt", Duration: time.Minute})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, alice.Unlock(time.Now(), token))
	})

	// A MOVE that submits only the source's token holds the unlocked
	// destination with a temporary lock while it runs.
	release, err := alice.Confirm(now, "/src.txt", "/dst.txt", webdav.Condition{Token: token})
	require.NoError(t, err)

	owners.mu.Lock()
	var hold string
	for candidate, owner := range owners.owners {
		if candidate != token && owner == "alice" {
			hold = candidate
		}
	}
	owners.mu.Unlock()
	require.NotEmpty(t, hold)
	require.ErrorIs(t, bob.Unlock(now, hold), webdav.ErrForbidden)
	_, err = bob.Confirm(now, "/dst.txt", "", webdav.Condition{Token: hold})
	require.ErrorIs(t, err, webdav.ErrConfirmationFailed)
	_, err = bob.Refresh(now, hold, time.Minute)
	require.ErrorIs(t, err, webdav.ErrNoSuchLock)

	release()

	// Releasing the hold through its owner also dropped the claim.
	_, ok := owners.owner(hold)
	require.False(t, ok)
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
