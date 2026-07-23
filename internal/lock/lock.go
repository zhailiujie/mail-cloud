package lock

import (
	"fmt"
	"os"
)

// FileLock is a cross-platform exclusive data-directory lock.
type FileLock struct {
	path string
	file *os.File
}

// Acquire opens path and takes an exclusive lock. Second instance fails.
func Acquire(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another mail-cloud instance is using this data directory: %w", err)
	}
	// Write pid for diagnostics (best-effort).
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	_ = f.Sync()
	return &FileLock{path: path, file: f}, nil
}

// Release unlocks and closes the lock file.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = unlockFile(l.file)
	err := l.file.Close()
	l.file = nil
	return err
}
