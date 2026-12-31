//go:build windows

package main

import (
	"errors"
	"syscall"
)

const errorSharingViolation = syscall.Errno(32)

// isLocked reports whether the operation failed because the file is read-only or open in another process.
func isLocked(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errorSharingViolation)
}

func isDirNotEmpty(err error) bool {
	return errors.Is(err, syscall.ERROR_DIR_NOT_EMPTY)
}

// lockFile takes an exclusive lock, or returns errAlreadyRunning if another process has it.
func lockFile(path string) (unlock func() error, err error) {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}

	// A share mode of zero prevents opening the file again until it's closed.
	handle, err := syscall.CreateFile(pathPtr, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, errorSharingViolation) {
		return nil, errAlreadyRunning
	} else if err != nil {
		return nil, err
	}

	return func() error { return syscall.CloseHandle(handle) }, nil
}
