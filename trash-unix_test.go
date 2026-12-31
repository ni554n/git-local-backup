//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMoveToFreedesktopTrash(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trashDir := filepath.Join(rootDir, "Trash")
	path := filepath.Join(rootDir, "100% ünï.txt")

	for _, content := range []string{"first\n", "second\n"} {
		writeFile(t, rootDir, filepath.Base(path), content)
		if err := moveToFreedesktopTrash(path, path, trashDir); err != nil {
			t.Fatal(err)
		}
	}

	assertMissing(t, rootDir, filepath.Base(path))
	assertFile(t, trashDir, "files/100% ünï.txt", "first\n")
	assertFile(t, trashDir, "files/100% ünï 2.txt", "second\n")

	info, err := os.ReadFile(filepath.Join(trashDir, "info", "100% ünï 2.txt.trashinfo"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(info), "[Trash Info]\nPath=/") || !strings.Contains(string(info), "/100%25%20%C3%BCn%C3%AF.txt\nDeletionDate=") {
		t.Fatalf("unexpected trash info:\n%s", info)
	}
}

func TestMoveToMacTrashKeepsExistingItems(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	trashDir := filepath.Join(rootDir, ".Trash")

	for _, content := range []string{"first\n", "second\n"} {
		writeFile(t, rootDir, "file.txt", content)
		if err := moveToMacTrash(filepath.Join(rootDir, "file.txt"), trashDir); err != nil {
			t.Fatal(err)
		}
	}

	assertFile(t, trashDir, "file.txt", "first\n")
	assertFile(t, trashDir, "file 2.txt", "second\n")
}
