package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/patent-dev/bulk-file-loader/internal/sources"
)

const (
	// partialSuffix marks a file that is being downloaded.
	partialSuffix = ".tmp"
	// resumeSuffix, after partialSuffix, names the file that records from
	// where a kept partial file can be continued.
	resumeSuffix = ".resume"
)

// newSuffix, after resumeSuffix, names the record while it is written.
const newSuffix = ".new"

var (
	// errPartialBusy tells that another download holds the partial file.
	errPartialBusy = errors.New("the partial file is being written by another download")
	// errLockHeld is what lockFile returns when another holder has the lock.
	errLockHeld = errors.New("file is locked")
	// errLockUnsupported is what lockFile returns on a file system that has
	// no locks.
	errLockUnsupported = errors.New("the file system does not support file locks")
)

// lockFile takes the exclusive lock of f without waiting. A variable so
// tests can stand in for a file system without locks.
var lockFile = lockFileOS

// noLockWarning logs once per process that partial files are not locked.
var noLockWarning sync.Once

// Test hooks, called between opening a partial file and locking it.
var (
	hookPartialOpened  func()
	hookExistingOpened func()
)

// lockPartial locks f. On a file system without locks the download goes on
// unlocked, as it does on platforms without a file lock: the queue's leases
// are then all that keeps two downloads of one file apart.
func lockPartial(f *os.File) error {
	err := lockFile(f)
	switch {
	case errors.Is(err, errLockHeld):
		return errPartialBusy
	case errors.Is(err, errLockUnsupported):
		noLockWarning.Do(func() {
			slog.Warn("The download directory does not support file locks; partial files are written without a lock",
				"file", f.Name(), "error", err)
		})
		return nil
	case err != nil:
		return fmt.Errorf("lock partial file: %w", err)
	}
	return nil
}

// atPath reports whether f is still the file at path: whoever held the lock
// before may have renamed or removed it since f was opened.
func atPath(f *os.File, path string) (bool, error) {
	held, err := f.Stat()
	if err != nil {
		return false, err
	}
	now, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(held, now), nil
}

// partial is the file a download is written to until it is complete. It is
// locked while open, so two downloads never write the same one, whatever
// the queue believes about who owns the job.
type partial struct {
	path string
	f    *os.File
	// from is where the download continues: the recorded resume point of an
	// earlier attempt, or zero.
	from sources.ResumePoint
}

// openPartial opens and locks the partial file at path, creating it when
// there is none. With resumable set, the file is cut back to its recorded
// resume point; without a usable record, and for every other source, it is
// emptied.
func openPartial(path string, resumable bool) (*partial, error) {
	var f *os.File
	for {
		var err error
		// Not truncated before the lock is held: the file may be another
		// download's.
		if f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o666); err != nil {
			return nil, err
		}
		if hookPartialOpened != nil {
			hookPartialOpened()
		}
		if err := lockPartial(f); err != nil {
			_ = f.Close()
			return nil, err
		}
		// The download that held the lock before may have removed the file
		// after it was opened here: then this is not the file at path.
		same, err := atPath(f, path)
		if same {
			break
		}
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	p := &partial{path: path, f: f}
	if resumable {
		if raw, err := os.ReadFile(path + resumeSuffix); err == nil {
			_ = json.Unmarshal(raw, &p.from)
		}
		// Without a validator nothing tells whether the source still has
		// the file these bytes belong to.
		if info, err := f.Stat(); err != nil || p.from.Offset <= 0 || p.from.Offset > info.Size() || p.from.Validator == "" {
			p.from = sources.ResumePoint{}
		}
	}
	// Left by an attempt that died while it wrote its record.
	_ = os.Remove(path + resumeSuffix + newSuffix)
	if p.from.Offset == 0 {
		_ = os.Remove(path + resumeSuffix)
	}
	// Bytes after the resume point were written by an attempt that did not
	// live to record them.
	if err := f.Truncate(p.from.Offset); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

// ctxReader reads from r until ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// rehash feeds the stored bytes to h, so the checksum covers the whole
// file, and leaves the file ready for appending.
func (p *partial) rehash(ctx context.Context, h hash.Hash) error {
	n, err := io.Copy(h, ctxReader{ctx, p.f})
	if err == nil && n != p.from.Offset {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// restart empties the file and forgets its resume point.
func (p *partial) restart() error {
	p.from = sources.ResumePoint{}
	_ = os.Remove(p.path + resumeSuffix)
	if err := p.f.Truncate(0); err != nil {
		return err
	}
	_, err := p.f.Seek(0, io.SeekStart)
	return err
}

// keep records that the download can be continued at the given point. The
// data is flushed first and the record replaced in one step, so a record
// never describes bytes that are not on disk.
func (p *partial) keep(at sources.ResumePoint) error {
	if err := p.f.Sync(); err != nil {
		return err
	}
	raw, err := json.Marshal(at)
	if err != nil {
		return err
	}
	record := p.path + resumeSuffix
	tmp, err := os.Create(record + newSuffix)
	if err != nil {
		return err
	}
	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(record+newSuffix, record)
	}
	if err != nil {
		_ = os.Remove(record + newSuffix)
	}
	return err
}

// discard removes the file and its record. The file goes while the lock is
// still held; where an open file cannot be removed it stays behind empty.
// Nothing is touched when the file is no longer the one at its path: then
// the path, and the record next to it, belong to another download.
func (p *partial) discard() {
	if same, _ := atPath(p.f, p.path); same {
		_ = os.Remove(p.path + resumeSuffix)
		_ = os.Remove(p.path + resumeSuffix + newSuffix)
		_ = p.f.Truncate(0)
		_ = os.Remove(p.path)
	}
	p.close()
}

// complete moves the finished file of size bytes to dst.
func (p *partial) complete(dst string, size int64) error {
	// Renamed while the lock is still held, so nothing can empty the file
	// on its way.
	err := os.Rename(p.path, dst)
	p.close()
	if err != nil {
		// Where an open file cannot be renamed, after closing it; the size
		// tells whether it was emptied in between.
		if err = os.Rename(p.path, dst); err == nil {
			if info, serr := os.Stat(dst); serr != nil || info.Size() != size {
				_ = os.Remove(dst)
				err = fmt.Errorf("the partial file changed while it was moved: %w", errors.Join(serr, io.ErrUnexpectedEOF))
			}
		}
	}
	if err == nil {
		_ = os.Remove(p.path + resumeSuffix)
		_ = os.Remove(p.path + resumeSuffix + newSuffix)
	}
	return err
}

// close releases the file and its lock.
func (p *partial) close() {
	if p.f != nil {
		_ = p.f.Close()
		p.f = nil
	}
}

// removePartial deletes the partial file at path and its record, unless a
// download holds it.
func removePartial(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(path + resumeSuffix)
			_ = os.Remove(path + resumeSuffix + newSuffix)
		}
		return
	}
	if hookExistingOpened != nil {
		hookExistingOpened()
	}
	if err := lockPartial(f); err != nil {
		_ = f.Close()
		return
	}
	// discard leaves everything alone if the file was completed (renamed
	// to its final name) or replaced since it was opened here.
	(&partial{path: path, f: f}).discard()
}
