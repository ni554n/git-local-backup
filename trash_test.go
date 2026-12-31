package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRunMovesOnlyUniqueBackupsToTrash(t *testing.T) {
	t.Parallel()
	projectDir := newPushedProject(t)
	rootDir := filepath.Dir(filepath.Dir(projectDir))

	// Removed from the project, or changed there since the last backup
	writeFile(t, rootDir, "backup/app/deleted.txt", "deleted\n")
	writeFile(t, rootDir, "backup/app/base.txt", "discarded changes\n")
	writeFile(t, rootDir, "backup/app/olddir/sub/one.txt", "one\n")
	writeFile(t, rootDir, "backup/app/olddir/two.txt", "two\n")
	// A removed project, including its repository
	writeFile(t, rootDir, "backup/gone/file.txt", "file\n")
	writeFile(t, rootDir, "backup/gone/.git/HEAD", "head\n")
	// Nothing would be lost
	writeFile(t, projectDir, "pushed.txt", "pushed\n")
	git(t, projectDir, "add", ".")
	git(t, projectDir, "commit", "-m", "pushed")
	git(t, projectDir, "push")
	writeFile(t, rootDir, "backup/app/pushed.txt", "pushed\n")
	writeFile(t, rootDir, "backup/app/.git/objects/00/old", "object\n")
	writeFile(t, rootDir, "backup/app/"+tempFilePrefix+"1"+tempFileSuffix, "interrupted\n")
	// Keeps the project's backup dir in use
	writeFile(t, projectDir, "new.txt", "new\n")

	cfg := testConfig(rootDir)
	trashed := []string{}
	cfg.moveToTrash = func(path string) error {
		relPath, err := filepath.Rel(cfg.backupPath, path)
		trashed = append(trashed, filepath.ToSlash(relPath))
		return errors.Join(err, os.RemoveAll(path))
	}

	if output, err := runForTest(cfg); err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}

	slices.Sort(trashed)
	want := []string{"app/base.txt", "app/deleted.txt", "app/olddir", "gone"}
	if !reflect.DeepEqual(trashed, want) {
		t.Fatalf("trashed = %#v, want %#v", trashed, want)
	}
	assertMissing(t, rootDir, "backup/app/pushed.txt")
	assertMissing(t, rootDir, "backup/app/.git")
	assertMissing(t, rootDir, "backup/app/"+tempFilePrefix+"1"+tempFileSuffix)
	assertFile(t, rootDir, "backup/app/new.txt", "new\n")
}

func TestRunKeepsBackupsThatCannotBeTrashed(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	newProject(t, rootDir, "projects/app")
	writeFile(t, rootDir, "backup/gone/file.txt", "gone\n")

	cfg := testConfig(rootDir)
	cfg.moveToTrash = func(string) error { return errors.New("no trash here") }

	output, err := runForTest(cfg)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}
	if !strings.Contains(output, "no trash here") {
		t.Fatalf("the problem wasn't reported\n%s", output)
	}
	assertFile(t, rootDir, "backup/gone/file.txt", "gone\n")
	assertFile(t, rootDir, "backup/app/file.txt", "file\n")
}

// Uses the real trash of the current user, so it only runs on request, like in the CI.
func TestMoveToSystemTrash(t *testing.T) {
	if os.Getenv("GIT_LOCAL_BACKUP_TEST_TRASH") != "1" {
		t.Skip("GIT_LOCAL_BACKUP_TEST_TRASH is not set")
	}

	// The temp dir can be on another disk, which might not have a trash.
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	rootDir, err := os.MkdirTemp(homeDir, "git-local-backup-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rootDir) })

	// The second round has the same names.
	for range 2 {
		writeFile(t, rootDir, "spaced file.txt", "file\n")
		writeFile(t, rootDir, "dir/sub/file.txt", "file\n")
		for _, name := range []string{"spaced file.txt", "dir"} {
			if err := moveToSystemTrash(filepath.Join(rootDir, name)); err != nil {
				t.Fatal(err)
			}
			assertMissing(t, rootDir, name)
		}
	}

	if err := moveToSystemTrash(filepath.Join(rootDir, "missing.txt")); err == nil {
		t.Fatal("moveToSystemTrash returned nil error for a missing file")
	}
}
