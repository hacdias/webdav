package lib

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/webdav"
)

func TestDirRenameAcrossDevices(t *testing.T) {
	root := makeTestDirectory(t, map[string][]byte{
		"file.txt":               []byte("file"),
		"folder/nested/file.txt": []byte("nested"),
		"probe":                  nil,
	})
	other, err := os.MkdirTemp("/dev/shm", "webdav-")
	if err != nil {
		t.Skipf("/dev/shm is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	if err := os.Rename(filepath.Join(root, "probe"), filepath.Join(other, "probe")); !isCrossDeviceError(err) {
		t.Skip("/dev/shm is on the same device as the temporary directory")
	}
	if err := os.Symlink(other, filepath.Join(root, "linked")); err != nil {
		t.Skipf("symbolic links are unavailable: %v", err)
	}

	dir := Dir{Dir: webdav.Dir(root)}
	require.NoError(t, dir.Rename(context.Background(), "/file.txt", "/linked/file.txt"))
	require.NoError(t, dir.Rename(context.Background(), "/folder", "/linked/folder"))

	require.NoFileExists(t, filepath.Join(root, "file.txt"))
	require.NoDirExists(t, filepath.Join(root, "folder"))
	data, err := os.ReadFile(filepath.Join(other, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, []byte("file"), data)
	data, err = os.ReadFile(filepath.Join(other, "folder", "nested", "file.txt"))
	require.NoError(t, err)
	require.Equal(t, []byte("nested"), data)
}
