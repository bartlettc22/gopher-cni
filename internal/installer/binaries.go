package install

import (
	"fmt"
	"os"
	"path/filepath"
)

// copyPluginBinary copies a CNI plugin binary file to the specified destination directory.
// The source file is copied to dstDir, preserving the original filename.
// The destination file is created with 0755 permissions (executable).
func copyPluginBinary(srcFilePath string, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}

	filename := filepath.Base(srcFilePath)
	dstPath := filepath.Join(dstDir, filename)

	log.Debug("copying CNI binary", "source", srcFilePath, "destination", dstPath)
	if err := copyFile(srcFilePath, dstPath); err != nil {
		return fmt.Errorf("failed to copy %s: %w", filename, err)
	}
	log.Debug("copied binary", "source", srcFilePath, "destination", dstPath)

	return nil
}

// copyFile copies a single file from src to dst with executable permissions (0755).
// dst is replaced atomically, so it can be a binary that is currently running.
func copyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer srcFile.Close()

	return writeFileAtomic(dst, srcFile, 0o755)
}
