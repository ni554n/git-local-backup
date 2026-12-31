//go:build !windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// moveToSystemTrash moves a file or a directory to the trash of the disk it's on. If that's not possible,
// it returns an error and leaves the item in place.
func moveToSystemTrash(path string) error {
	device, err := deviceOf(path)
	if err != nil {
		return err
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	// Moving to the trash is a rename, which only works on the same disk. Other disks have their own trash.
	homeDevice, err := deviceOf(homeDir)
	isHomeDisk := err == nil && homeDevice == device
	uid := strconv.Itoa(os.Getuid())

	if runtime.GOOS == "darwin" {
		trashDir := filepath.Join(homeDir, ".Trash")
		if !isHomeDisk {
			trashDir = filepath.Join(topDirOf(path, device), ".Trashes", uid)
		}
		return moveToMacTrash(path, trashDir)
	}

	if isHomeDisk {
		dataDir := os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(dataDir) {
			dataDir = filepath.Join(homeDir, ".local", "share")
		}
		return moveToFreedesktopTrash(path, path, filepath.Join(dataDir, "Trash"))
	}

	topDir := topDirOf(path, device)
	relPath, err := filepath.Rel(topDir, path)
	if err != nil {
		return err
	}
	return moveToFreedesktopTrash(path, relPath, filepath.Join(topDir, ".Trash-"+uid))
}

func moveToMacTrash(path, trashDir string) error {
	if err := os.MkdirAll(trashDir, 0700); err != nil {
		return err
	}

	for attempt := 1; ; attempt++ {
		trashPath := filepath.Join(trashDir, trashName(path, attempt))
		if _, err := os.Lstat(trashPath); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		return os.Rename(path, trashPath)
	}
}

// moveToFreedesktopTrash follows https://specifications.freedesktop.org/trash-spec/latest/
// so that desktop environments can list the item and restore it to originalPath.
func moveToFreedesktopTrash(path, originalPath, trashDir string) error {
	filesDir := filepath.Join(trashDir, "files")
	infoDir := filepath.Join(trashDir, "info")
	for _, dir := range []string{filesDir, infoDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}

	info := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		(&url.URL{Path: originalPath}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))

	for attempt := 1; ; attempt++ {
		name := trashName(path, attempt)
		trashPath := filepath.Join(filesDir, name)
		if _, err := os.Lstat(trashPath); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		// Creating the info file reserves the name.
		infoPath := filepath.Join(infoDir, name+".trashinfo")
		infoFile, err := os.OpenFile(infoPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return err
		}

		_, err = infoFile.WriteString(info)
		if closeErr := infoFile.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(path, trashPath)
		}
		if err != nil {
			os.Remove(infoPath)
		}
		return err
	}
}

// trashName returns the file name, numbered from the second attempt on. Very long names
// are shortened to leave room for the number and the .trashinfo extension.
func trashName(path string, attempt int) string {
	name := filepath.Base(path)
	if len(name) > 200 {
		name = name[:200]
	}
	if attempt == 1 {
		return name
	}

	ext := filepath.Ext(name)
	return fmt.Sprintf("%s %d%s", name[:len(name)-len(ext)], attempt, ext)
}

func deviceOf(path string) (uint64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("can't determine the disk of %s", path)
	}

	return uint64(stat.Dev), nil
}

// topDirOf returns the mount point of the disk that contains path.
func topDirOf(path string, device uint64) string {
	for {
		parent := filepath.Dir(path)
		if parentDevice, err := deviceOf(parent); parent == path || err != nil || parentDevice != device {
			return path
		}
		path = parent
	}
}
