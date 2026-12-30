package install

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// writeFileAtomic writes the contents of src to path with the given permissions, replacing
// any existing file. It writes to a temporary file and renames it, so other processes see
// either the old file or the complete new one, and a binary can be replaced while it runs.
// If path is a symlink, the file it points to is replaced, not the link.
func writeFileAtomic(path string, src io.Reader, perm os.FileMode) (err error) {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to resolve path: %w", err)
	}

	// The temporary file must be in the same directory, because a rename can't cross
	// filesystems. Its extension keeps it from being read as a CNI config. The name is
	// fixed so that one left behind by a crash is replaced by the next write.
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to remove old temporary file: %w", err)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("failed to create temporary file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()

	if _, err := io.Copy(f, src); err != nil {
		return fmt.Errorf("failed to write temporary file: %w", err)
	}
	// The mode given to OpenFile is reduced by the umask
	if err := f.Chmod(perm); err != nil {
		return fmt.Errorf("failed to chmod temporary file: %w", err)
	}
	// Sync before renaming, so that a crash can't leave an empty file at path
	if err := f.Sync(); err != nil {
		return fmt.Errorf("failed to sync temporary file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close temporary file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("failed to rename temporary file: %w", err)
	}
	return nil
}
