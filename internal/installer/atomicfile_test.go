package install

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireOnlyFile checks that dir contains just the named file, so no temporary file is left.
func requireOnlyFile(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, name, entries[0].Name())
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestWriteFileAtomic(t *testing.T) {
	t.Run("does not modify the old file in place", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
		old, err := os.Open(path)
		require.NoError(t, err)
		defer old.Close()

		require.NoError(t, writeFileAtomic(path, strings.NewReader("new"), 0o600))

		data, err := io.ReadAll(old)
		require.NoError(t, err)
		assert.Equal(t, "old", string(data))
		assert.Equal(t, "new", readFile(t, path))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		requireOnlyFile(t, dir, "file")
	})

	t.Run("keeps the old file if writing fails", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
		errRead := errors.New("read failed")

		err := writeFileAtomic(path, io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(errRead)), 0o644)

		require.ErrorIs(t, err, errRead)
		assert.Equal(t, "old", readFile(t, path))
		requireOnlyFile(t, dir, "file")
	})

	t.Run("replaces a temporary file left by a crash", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".file.tmp"), []byte("a partial write"), 0o644))

		require.NoError(t, writeFileAtomic(path, strings.NewReader("new"), 0o644))

		assert.Equal(t, "new", readFile(t, path))
		requireOnlyFile(t, dir, "file")
	})

	t.Run("replaces the target of a symlink", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target")
		require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
		link := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(target, link))

		require.NoError(t, writeFileAtomic(link, strings.NewReader("new"), 0o644))

		got, err := os.Readlink(link)
		require.NoError(t, err)
		assert.Equal(t, target, got)
		assert.Equal(t, "new", readFile(t, target))
	})
}

// TestWriteCNIConfigMap_KeepsMode checks that a CNI config file with restricted
// permissions does not become world-readable.
func TestWriteCNIConfigMap_KeepsMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "10-test.conflist")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))

	require.NoError(t, writeCNIConfigMap(path, map[string]any{"name": "test"}))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.JSONEq(t, `{"name": "test"}`, readFile(t, path))
}
