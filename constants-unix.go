//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
)

// isLocked is always false, because open and read-only files can be replaced and removed.
func isLocked(error) bool {
	return false
}

// POSIX allows rmdir to report a non-empty directory with either ENOTEMPTY or EEXIST.
func isDirNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}

// lockFile takes an exclusive lock, or returns errAlreadyRunning if another process has it.
func lockFile(path string) (unlock func() error, err error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errAlreadyRunning
		}
		return nil, err
	}

	return func() error {
		// Closing isn't enough: a child process that is just being started can still have a copy of the
		// file descriptor, which would keep the lock for a moment.
		return errors.Join(syscall.Flock(int(file.Fd()), syscall.LOCK_UN), file.Close())
	}, nil
}
