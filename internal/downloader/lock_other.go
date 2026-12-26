//go:build !unix && !windows

package downloader

import "os"

// lockFileOS does nothing where the platform offers no file lock.
func lockFileOS(*os.File) error { return nil }
