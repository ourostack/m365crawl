//go:build windows

package store

import (
	"errors"
	"os"
	"sync"

	"github.com/ourostack/m365crawl/internal/errs"
	"golang.org/x/sys/windows"
)

// AcquireLock takes the exclusive, non-blocking run lock on <dbPath>.lock. A second holder gets
// the coded `locked` error at once. The lock is also released if the process dies. release is
// idempotent. A side lock is checked as the archive it belongs to.
func AcquireLock(dbPath string) (release func(), err error) {
	return AcquireLockFor(dbPath, lockedArchive(dbPath))
}

// AcquireLockFor takes the run lock on <path>.lock for a command that uses archive, which may be
// empty. The archive is checked first, because securing the default folder would otherwise hide
// that the archive in it was open to others.
func AcquireLockFor(path, archive string) (release func(), err error) {
	if archive != "" {
		if err := CheckArchiveForWrite(archive); err != nil {
			var coded *errs.Coded
			if errors.As(err, &coded) {
				return nil, err
			}
			return nil, errs.DBError(err)
		}
	}
	if err := prepareArchiveDir(path); err != nil {
		mapped := mapArchiveOpenError(err)
		var coded *errs.Coded
		if errors.As(mapped, &coded) {
			return nil, mapped
		}
		return nil, errs.DBError(err)
	}
	f, err := os.OpenFile(lockPath(path), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the caller chose the archive path
	if err != nil {
		return nil, errs.DBError(err)
	}
	if err := secureLockHandle(f); err != nil {
		_ = f.Close()
		return nil, errs.DBError(err)
	}
	if err := lockFileEx(f); err != nil {
		_ = f.Close()
		if isLockContention(err) {
			return nil, errs.Locked("another m365crawl run holds the archive lock " + lockPath(path))
		}
		return nil, errs.DBError(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unlockFileEx(f)
			_ = f.Close()
		})
	}, nil
}

func lockFileEx(f *os.File) error {
	return windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		^uint32(0),
		^uint32(0),
		&windows.Overlapped{},
	)
}

func unlockFileEx(f *os.File) error {
	return windows.UnlockFileEx(
		windows.Handle(f.Fd()),
		0,
		^uint32(0),
		^uint32(0),
		&windows.Overlapped{},
	)
}

func isLockContention(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
