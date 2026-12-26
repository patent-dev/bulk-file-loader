//go:build unix

package downloader

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/patent-dev/bulk-file-loader/internal/database"
	"golang.org/x/sys/unix"
)

func TestLockErrorTellsBusyFromUnsupported(t *testing.T) {
	cases := []struct {
		errno unix.Errno
		want  error
	}{
		// Another process holds the lock.
		{unix.EWOULDBLOCK, errLockHeld},
		{unix.EAGAIN, errLockHeld},
		// NFS without a lock daemon, network and FUSE mounts.
		{unix.ENOLCK, errLockUnsupported},
		{unix.ENOTSUP, errLockUnsupported},
		{unix.EOPNOTSUPP, errLockUnsupported},
		{unix.ENOSYS, errLockUnsupported},
		// Anything else is a failure of its own.
		{unix.EIO, unix.EIO},
		{unix.EBADF, unix.EBADF},
	}
	for _, c := range cases {
		err := lockError(c.errno)
		if !errors.Is(err, c.want) || !errors.Is(err, c.errno) && c.want != errLockHeld {
			t.Errorf("lockError(%v) = %v, want %v", c.errno, err, c.want)
		}
		if c.want == c.errno && (errors.Is(err, errLockHeld) || errors.Is(err, errLockUnsupported)) {
			t.Errorf("lockError(%v) = %v, want neither busy nor unsupported", c.errno, err)
		}
	}
	if err := lockError(nil); err != nil {
		t.Errorf("lockError(nil) = %v", err)
	}
}

// failingLock makes every lock attempt fail as flock does with errno.
func failingLock(t *testing.T, errno unix.Errno) {
	t.Helper()
	lockFile = func(*os.File) error { return lockError(errno) }
	t.Cleanup(func() { lockFile = lockFileOS })
}

func TestDownloadOnFileSystemWithoutLocks(t *testing.T) {
	fastQueue(t)
	// flock on NFS without a lock daemon.
	failingLock(t, unix.ENOLCK)
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag, script: []scriptedStream{{cut: 15000}}}
	db, d, id := rangeQueue(t, a)
	runBatch(t, d, "worker", []string{id})

	// The file is downloaded without a lock, partial file and all.
	stored, entry := downloadedFile(t, db, id)
	if !bytes.Equal(stored, content) || entry.ResumedFrom != 15000 {
		t.Errorf("stored %d bytes continued from %d, want the %d byte file continued from 15000", len(stored), entry.ResumedFrom, len(content))
	}
	if n := len(a.requests()); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

func TestLockFailureIsAFailedAttempt(t *testing.T) {
	fastQueue(t)
	failingLock(t, unix.EIO)
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.MaxAttempts = 2
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	job := jobsByState(t, db)[ids[0]]
	if job.State != database.JobFailed || job.Attempts != 2 || !strings.Contains(job.LastError, "lock partial file") ||
		!strings.Contains(job.LastError, unix.EIO.Error()) {
		t.Errorf("job = %s, attempts %d, last error %q; want it failed after 2 attempts with the lock error", job.State, job.Attempts, job.LastError)
	}
	var entries int64
	db.Model(&database.DownloadEntry{}).Where("status = ?", database.DownloadStatusFailed).Count(&entries)
	if entries != 2 || len(a.requests()) != 0 {
		t.Errorf("failed entries = %d, requests = %d; want both attempts on record and nothing requested", entries, len(a.requests()))
	}
}
