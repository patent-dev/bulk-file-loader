//go:build windows

package downloader

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// lockFileOS takes an exclusive lock on f without waiting. The lock ends
// when f is closed or the process dies.
func lockFileOS(f *os.File) error {
	// The byte range lies beyond any file: it bars a second holder of the
	// lock without barring reads of the content.
	return lockError(windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{OffsetHigh: 0x7fffffff}))
}

// lockError tells a held lock and a file system without locks apart from
// every other failure.
func lockError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
		return errLockHeld
	case errors.Is(err, windows.ERROR_NOT_SUPPORTED), errors.Is(err, windows.ERROR_INVALID_FUNCTION):
		return fmt.Errorf("%w: %w", errLockUnsupported, err)
	}
	return err
}
