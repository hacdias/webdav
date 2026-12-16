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

	locks := newLockSystem(newLockStore(webdav.NewMemLS()), filepath.Join(t.TempDir(), "nested"), "", false)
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
	parent := newLockSystem(shared, parentDirectory, "parent", false)
	child := newLockSystem(shared, childDirectory, "child", false)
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
	require.Equal(t, path.Join(filepath.ToSlash(childDirectory), "file.txt"), key)
}

func TestMultiDirLockSystemUsesSlashSeparatedKeys(t *testing.T) {
	t.Parallel()

	mounts := DirectoryMounts{{Name: "docs", Path: filepath.Join(t.TempDir(), "docs")}}
	locks := newMultiDirLockSystem(newLockStore(webdav.NewMemLS()), mounts, "", false)

	key, err := locks.resolve("/docs/report.txt")
	require.NoError(t, err)
	require.Equal(t, path.Join(filepath.ToSlash(mounts[0].Path), "report.txt"), key)
	require.NotContains(t, key, "\\")
}

func TestLockSystemRefreshReportsRequestPath(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	now := time.Now()

	for name, locks := range map[string]*lockSystem{
		"/a.txt":      newLockSystem(newLockStore(webdav.NewMemLS()), dir, "", false),
		"/docs/a.txt": newMultiDirLockSystem(newLockStore(webdav.NewMemLS()), DirectoryMounts{{Name: "docs", Path: dir}}, "", false),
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

func TestLockSystemCaseFolding(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "DataDir")
	now := time.Now()

	t.Run("case-insensitive single dir folds case and Unicode normalization", func(t *testing.T) {
		t.Parallel()

		locks := newLockSystem(newLockStore(webdav.NewMemLS()), dir, "alice", true)

		token, err := locks.Create(now, webdav.LockDetails{Root: "/Doc.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/doc.txt", Duration: time.Minute, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)

		details, err := locks.Refresh(now, token, time.Minute)
		require.NoError(t, err)
		require.Equal(t, "/doc.txt", details.Root)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/caf\u00e9.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/cafe\u0301.txt", Duration: time.Minute, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)
	})

	t.Run("case-insensitive multi dir folds and unresolves", func(t *testing.T) {
		t.Parallel()

		locks := newMultiDirLockSystem(newLockStore(webdav.NewMemLS()), DirectoryMounts{{Name: "Docs", Path: dir}}, "alice", true)

		token, err := locks.Create(now, webdav.LockDetails{Root: "/Docs/Report.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/Docs/report.txt", Duration: time.Minute, ZeroDepth: true})
		require.ErrorIs(t, err, webdav.ErrLocked)

		details, err := locks.Refresh(now, token, time.Minute)
		require.NoError(t, err)
		require.Equal(t, "/Docs/report.txt", details.Root)
	})

	t.Run("case-sensitive dir keeps distinct case spellings separate", func(t *testing.T) {
		t.Parallel()

		locks := newLockSystem(newLockStore(webdav.NewMemLS()), dir, "alice", false)

		_, err := locks.Create(now, webdav.LockDetails{Root: "/Doc.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)

		_, err = locks.Create(now, webdav.LockDetails{Root: "/doc.txt", Duration: time.Minute, ZeroDepth: true})
		require.NoError(t, err)
	})
}

func TestLockSystemTokenOwnership(t *testing.T) {
	t.Parallel()

	store := newLockStore(webdav.NewMemLS())
	dir := t.TempDir()
	alice := newLockSystem(store, dir, "alice:user <1>", false)
	bob := newLockSystem(store, dir, "bob", false)
	anon := newLockSystem(store, dir, "", false)
	now := time.Now()

	token, err := alice.Create(now, webdav.LockDetails{Root: "/file.txt", Duration: time.Minute, ZeroDepth: true})
	require.NoError(t, err)

	// Neither another user nor an unauthenticated principal may use or tamper with the token.
	for _, other := range []*lockSystem{bob, anon} {
		_, err = other.Confirm(now, "/file.txt", "", webdav.Condition{Token: token})
		require.ErrorIs(t, err, webdav.ErrConfirmationFailed)

		_, err = other.Refresh(now, token, time.Minute)
		require.ErrorIs(t, err, webdav.ErrNoSuchLock)

		err = other.Unlock(now, token)
		require.ErrorIs(t, err, webdav.ErrNoSuchLock)
	}

	// Negated condition must not bypass a lock.
	_, err = alice.Confirm(now, "/file.txt", "", webdav.Condition{Not: true, Token: token})
	require.ErrorIs(t, err, webdav.ErrConfirmationFailed)

	// Forged raw token without a valid MAC is rejected.
	err = bob.Unlock(now, "1")
	require.ErrorIs(t, err, webdav.ErrNoSuchLock)

	// The owner can confirm, refresh, and unlock the lock.
	release, err := alice.Confirm(now, "/file.txt", "", webdav.Condition{Token: token})
	require.NoError(t, err)
	release()

	_, err = alice.Refresh(now, token, time.Minute)
	require.NoError(t, err)

	require.NoError(t, alice.Unlock(now, token))
}

func TestLockSystemExpiredDescendantDoesNotBlockFolder(t *testing.T) {
	t.Parallel()

	store := newLockStore(webdav.NewMemLS())
	locks := newLockSystem(store, t.TempDir(), "alice", false)
	now := time.Now()

	_, err := locks.Create(now, webdav.LockDetails{Root: "/d/f.txt", Duration: time.Second, ZeroDepth: true})
	require.NoError(t, err)

	r, err := locks.resolve("/d")
	require.NoError(t, err)
	require.True(t, store.hasUnconfirmedDescendant(now, r, nil))
	require.False(t, store.hasUnconfirmedDescendant(now.Add(2*time.Second), r, nil))
}
