package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGitFilesToBackupIncludesLocalChangesOnly(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	remoteDir := filepath.Join(rootDir, "remote.git")
	projectDir := filepath.Join(rootDir, "project")
	otherDir := filepath.Join(rootDir, "other")

	git(t, rootDir, "init", "--bare", "-b", "main", remoteDir)
	git(t, rootDir, "init", "-b", "main", projectDir)
	configureGitUser(t, projectDir)

	writeFile(t, projectDir, "base.txt", "base\n")
	git(t, projectDir, "add", "base.txt")
	git(t, projectDir, "commit", "-m", "base")
	git(t, projectDir, "remote", "add", "origin", remoteDir)
	git(t, projectDir, "push", "-u", "origin", "main")

	git(t, rootDir, "clone", remoteDir, otherDir)
	configureGitUser(t, otherDir)
	writeFile(t, otherDir, "remote-only.txt", "remote\n")
	git(t, otherDir, "add", "remote-only.txt")
	git(t, otherDir, "commit", "-m", "remote only")
	git(t, otherDir, "push", "origin", "main")

	writeFile(t, projectDir, "local-commit.txt", "local commit\n")
	git(t, projectDir, "add", "local-commit.txt")
	git(t, projectDir, "commit", "-m", "local commit")

	writeFile(t, projectDir, "base.txt", "local working tree change\n")
	writeFile(t, projectDir, "staged.txt", "staged\n")
	git(t, projectDir, "add", "staged.txt")
	writeFile(t, projectDir, "untracked.txt", "untracked\n")
	git(t, projectDir, "fetch", "origin")

	files := gitFilesToBackupOrFail(t, projectDir)

	expectedFiles := []string{
		"base.txt",
		"local-commit.txt",
		"staged.txt",
		"untracked.txt",
	}
	if !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("files = %#v, want %#v", files, expectedFiles)
	}
}

func TestGitFilesToBackupStillIncludesWorkingChangesWithoutRemote(t *testing.T) {
	t.Parallel()
	projectDir := filepath.Join(t.TempDir(), "project")

	git(t, "", "init", "-b", "main", projectDir)
	configureGitUser(t, projectDir)

	writeFile(t, projectDir, "tracked.txt", "tracked\n")
	git(t, projectDir, "add", "tracked.txt")
	git(t, projectDir, "commit", "-m", "base")

	writeFile(t, projectDir, "tracked.txt", "changed\n")
	writeFile(t, projectDir, "staged.txt", "staged\n")
	git(t, projectDir, "add", "staged.txt")
	writeFile(t, projectDir, "untracked.txt", "untracked\n")

	files := gitFilesToBackupOrFail(t, projectDir)

	expectedFiles := []string{
		"staged.txt",
		"tracked.txt",
		"untracked.txt",
	}
	if !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("files = %#v, want %#v", files, expectedFiles)
	}
}

func TestGitFilesToBackupIncludesUnpushedCommitsOfBranchWithoutUpstream(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	remoteDir := filepath.Join(rootDir, "remote.git")
	projectDir := filepath.Join(rootDir, "project")

	git(t, rootDir, "init", "--bare", "-b", "main", remoteDir)
	git(t, rootDir, "init", "-b", "main", projectDir)
	configureGitUser(t, projectDir)

	writeFile(t, projectDir, "base.txt", "base\n")
	git(t, projectDir, "add", "base.txt")
	git(t, projectDir, "commit", "-m", "base")
	git(t, projectDir, "remote", "add", "origin", remoteDir)
	git(t, projectDir, "push", "-u", "origin", "main")

	// A new local branch has no upstream and no same-named remote branch.
	git(t, projectDir, "checkout", "-b", "feature")
	writeFile(t, projectDir, "feature.txt", "feature\n")
	git(t, projectDir, "add", "feature.txt")
	git(t, projectDir, "commit", "-m", "feature")

	expectedFiles := []string{"feature.txt"}
	if files := gitFilesToBackupOrFail(t, projectDir); !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("files = %#v, want %#v", files, expectedFiles)
	}

	// Same for a detached HEAD.
	git(t, projectDir, "checkout", "--detach")
	if files := gitFilesToBackupOrFail(t, projectDir); !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("detached files = %#v, want %#v", files, expectedFiles)
	}
}

func TestGitFilesToBackupHandlesSpecialFileNames(t *testing.T) {
	t.Parallel()
	projectDir := filepath.Join(t.TempDir(), "project")

	git(t, "", "init", "-b", "main", projectDir)
	configureGitUser(t, projectDir)

	writeFile(t, projectDir, "tracked.txt", "tracked\n")
	writeFile(t, projectDir, "deleted.txt", "deleted\n")
	git(t, projectDir, "add", ".")
	git(t, projectDir, "commit", "-m", "base")

	// git quotes these names unless -z is used.
	writeFile(t, projectDir, "ünïcode name.txt", "unicode\n")
	if runtime.GOOS != "windows" {
		writeFile(t, projectDir, "dir with space/quote\"d.txt", "quoted\n")
	}
	writeFile(t, projectDir, "tracked.txt", "changed\n")
	if err := os.Remove(filepath.Join(projectDir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}

	// Untracked nested repositories are reported as directories and must be skipped.
	git(t, projectDir, "init", "nested")
	writeFile(t, projectDir, "nested/file.txt", "nested\n")

	files := gitFilesToBackupOrFail(t, projectDir)

	expectedFiles := []string{
		"tracked.txt",
		"ünïcode name.txt",
	}
	if runtime.GOOS != "windows" {
		expectedFiles = append([]string{filepath.Join("dir with space", "quote\"d.txt")}, expectedFiles...)
	}
	if !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("files = %#v, want %#v", files, expectedFiles)
	}
}

func TestGitFilesToBackupWorksWithoutCommits(t *testing.T) {
	t.Parallel()
	projectDir := filepath.Join(t.TempDir(), "project")

	git(t, "", "init", "-b", "main", projectDir)
	writeFile(t, projectDir, "staged.txt", "staged\n")
	git(t, projectDir, "add", "staged.txt")
	writeFile(t, projectDir, "untracked.txt", "untracked\n")

	expectedFiles := []string{"staged.txt", "untracked.txt"}
	if files := gitFilesToBackupOrFail(t, projectDir); !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("files = %#v, want %#v", files, expectedFiles)
	}
}

func TestRunSynchronizesBackupDirectory(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	projectsDir := filepath.Join(rootDir, "projects")
	backupDir := filepath.Join(rootDir, "backup", "not-yet-created")
	projectDir := filepath.Join(projectsDir, "project")

	git(t, "", "init", "-b", "main", projectDir)
	configureGitUser(t, projectDir)
	writeFile(t, projectDir, ".gitignore", ".env\nbuild/\n")
	writeFile(t, projectDir, "tracked.txt", "tracked\n")
	git(t, projectDir, "add", ".")
	git(t, projectDir, "commit", "-m", "base")

	writeFile(t, projectDir, ".env", "SECRET=1\n")
	writeFile(t, projectDir, "build/out.bin", "ignored\n")
	writeFile(t, projectDir, "tracked.txt", "changed\n")
	writeFile(t, projectDir, "untracked.txt", "untracked\n")

	// Not a git project: ignored.
	writeFile(t, projectsDir, "plain/file.txt", "plain\n")

	// A broken project: its existing backup must survive.
	writeFile(t, projectsDir, "broken/.git", "gitdir: does-not-exist\n")
	writeFile(t, backupDir, "broken/keep.txt", "keep\n")

	cfg := config{
		projectsPath:  projectsDir,
		backupPath:    backupDir,
		remoteName:    "origin",
		forceIncludes: []string{".env", "untracked.txt"},
	}

	output, err := runForTest(cfg)
	if err == nil {
		t.Fatalf("run returned nil error despite the broken project\n%s", output)
	}

	assertFile(t, backupDir, "broken/keep.txt", "keep\n")
	assertFile(t, backupDir, "project/.env", "SECRET=1\n")
	assertFile(t, backupDir, "project/tracked.txt", "changed\n")
	assertFile(t, backupDir, "project/untracked.txt", "untracked\n")
	assertMissing(t, backupDir, "project/build/out.bin")
	assertMissing(t, backupDir, "plain")

	if err := os.RemoveAll(filepath.Join(projectsDir, "broken")); err != nil {
		t.Fatal(err)
	}

	// Nothing changed, so a dry run reports nothing; also no duplicate from force-including untracked.txt.
	cfg.dryRun = true
	output, err = runForTest(cfg)
	if err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, output)
	}
	if want := "- " + filepath.Join("broken", "keep.txt"); !strings.Contains(output, want) || strings.Contains(output, "+ ") {
		t.Fatalf("unexpected dry run output:\n%s", output)
	}
	assertFile(t, backupDir, "broken/keep.txt", "keep\n")

	// Same size, new content; and a backup with an old mtime but identical content.
	writeFile(t, projectDir, "tracked.txt", "CHANGED\n")
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(backupDir, "project", ".env"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Stale files and dirs, including a read-only one like the ones in .git/objects.
	writeFile(t, backupDir, "project/stale/old.txt", "old\n")
	readOnlyPath := filepath.Join(backupDir, "project", "read-only.txt")
	writeFile(t, backupDir, "project/read-only.txt", "read only\n")
	if err := os.Chmod(readOnlyPath, 0444); err != nil {
		t.Fatal(err)
	}

	output, err = runForTest(cfg)
	if err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, output)
	}
	expectedOutput := []string{
		"- " + filepath.Join("broken", "keep.txt") + " (to trash)",
		"- " + filepath.Join("project", "read-only.txt") + " (to trash)",
		"- " + filepath.Join("project", "stale", "old.txt") + " (to trash)",
		"+ " + filepath.Join("project", "tracked.txt"),
	}
	if got := outputLines(output); !reflect.DeepEqual(got, expectedOutput) {
		t.Fatalf("dry run output = %#v, want %#v", got, expectedOutput)
	}

	cfg.dryRun = false
	output, err = runForTest(cfg)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}

	assertFile(t, backupDir, "project/tracked.txt", "CHANGED\n")
	assertMissing(t, backupDir, "broken")
	assertMissing(t, backupDir, "project/read-only.txt")
	assertMissing(t, backupDir, "project/stale")

	// The identical .env backup got its mtime refreshed instead of being copied.
	srcInfo, _ := os.Stat(filepath.Join(projectDir, ".env"))
	dstInfo, _ := os.Stat(filepath.Join(backupDir, "project", ".env"))
	if !srcInfo.ModTime().Equal(dstInfo.ModTime()) {
		t.Fatalf(".env mtime = %v, want %v", dstInfo.ModTime(), srcInfo.ModTime())
	}

	// No temporary files are left behind.
	cfg.dryRun = true
	if output, _ := runForTest(cfg); len(outputLines(output)) != 0 {
		t.Fatalf("backup not in sync after run:\n%s", output)
	}
}

func TestCopyFileReplacesReadOnlyBackup(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	srcPath := filepath.Join(rootDir, "src.txt")
	dstPath := filepath.Join(rootDir, "backup", "dst.txt")

	writeFile(t, rootDir, "src.txt", "new\n")
	writeFile(t, rootDir, "backup/dst.txt", "old\n")
	if err := os.Chmod(srcPath, 0444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(srcPath, 0644)
		os.Chmod(dstPath, 0644)
	})
	if err := os.Chmod(dstPath, 0444); err != nil {
		t.Fatal(err)
	}

	if err := copyFile(srcPath, dstPath); err != nil {
		t.Fatalf("copyFile returned error: %v", err)
	}
	assertFile(t, rootDir, "backup/dst.txt", "new\n")

	// The copy of a read-only source stays replaceable.
	if err := copyFile(srcPath, dstPath); err != nil {
		t.Fatalf("second copyFile returned error: %v", err)
	}
}

func gitFilesToBackupOrFail(t *testing.T, projectDir string) []string {
	t.Helper()

	result, err := gitFilesToBackup(projectDir, "origin")
	if err != nil {
		t.Fatalf("gitFilesToBackup returned error: %v", err)
	}

	return result.files
}

func runForTest(cfg config) (string, error) {
	var stdout, stderr bytes.Buffer
	cfg.stdout = &stdout
	cfg.stderr = &stderr
	if cfg.moveToTrash == nil {
		cfg.moveToTrash = func(path string) error {
			trashDir := filepath.Join(filepath.Dir(cfg.projectsPath), "test-trash")
			if err := os.MkdirAll(trashDir, 0755); err != nil {
				return err
			}
			return os.Rename(path, filepath.Join(trashDir, filepath.Base(path)))
		}
	}
	if cfg.lockDir == "" {
		cfg.lockDir = filepath.Join(filepath.Dir(cfg.projectsPath), "test-locks")
	}

	err := run(cfg)

	return stdout.String() + stderr.String(), err
}

// outputLines returns the change lines of a dry run's output.
func outputLines(output string) []string {
	lines := []string{}
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "+ ") || strings.HasPrefix(line, "- ") {
			lines = append(lines, line)
		}
	}

	return lines
}

func assertFile(t *testing.T, dir, name, content string) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("failed to read %s: %v", name, err)
	}
	if string(data) != content {
		t.Fatalf("%s = %q, want %q", name, data, content)
	}
}

func assertMissing(t *testing.T, dir, name string) {
	t.Helper()

	if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name))); !os.IsNotExist(err) {
		t.Fatalf("%s exists, want it missing (err: %v)", name, err)
	}
}

func TestNormalizeForceIncludeRejectsEscapes(t *testing.T) {
	t.Parallel()
	rejectedPaths := []string{
		"",
		".",
		"..",
		"../secret",
	}

	if runtime.GOOS == "windows" {
		rejectedPaths = append(rejectedPaths, `C:\secret`)
	} else {
		rejectedPaths = append(rejectedPaths, "/secret")
	}

	for _, path := range rejectedPaths {
		t.Run(path, func(t *testing.T) {
			if _, err := normalizeForceInclude(path); err == nil {
				t.Fatalf("normalizeForceInclude(%q) returned nil error", path)
			}
		})
	}

	normalizedPath, err := normalizeForceInclude("dir/file.txt")
	if err != nil {
		t.Fatalf("normalizeForceInclude returned error: %v", err)
	}

	if normalizedPath != filepath.Join("dir", "file.txt") {
		t.Fatalf("normalizedPath = %q", normalizedPath)
	}
}

func TestValidateConfiguredPathsRejectsOverlappingDirectories(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	projectsDir := filepath.Join(rootDir, "projects")
	backupDir := filepath.Join(rootDir, "backup")
	mkdirAll(t, projectsDir)
	mkdirAll(t, backupDir)

	if err := validateConfiguredPaths(projectsDir, backupDir); err != nil {
		t.Fatalf("validateConfiguredPaths returned error for sibling dirs: %v", err)
	}

	overlappingCases := map[string]string{
		"same":                 projectsDir,
		"backup inside source": filepath.Join(projectsDir, "backup"),
		"source inside backup": rootDir,
	}

	for name, candidateBackupDir := range overlappingCases {
		t.Run(name, func(t *testing.T) {
			if err := validateConfiguredPaths(projectsDir, candidateBackupDir); err == nil {
				t.Fatalf("validateConfiguredPaths(%q, %q) returned nil error", projectsDir, candidateBackupDir)
			}
		})
	}
}

func configureGitUser(t *testing.T, dir string) {
	t.Helper()

	git(t, dir, "config", "user.email", "test@example.com")
	git(t, dir, "config", "user.name", "Test User")
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}

	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, output)
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()

	path := filepath.Join(dir, name)
	mkdirAll(t, filepath.Dir(path))

	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatalf("failed to create %s: %v", path, err)
	}
}
