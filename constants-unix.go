//go:build !windows

package main

import (
	"errors"
	"syscall"
)

func isAccessDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// POSIX allows rmdir to report a non-empty directory with either ENOTEMPTY or EEXIST.
func isDirNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}
