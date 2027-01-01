package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestMain lets the test binary act as the real CLI, so that flag handling can be tested.
func TestMain(m *testing.M) {
	if os.Getenv("GIT_LOCAL_BACKUP_TEST_CLI") == "1" {
		main()
		os.Exit(0)
	}

	os.Exit(m.Run())
}

func TestCLIRejectsUnquotedPathsWithSpaces(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	newProject(t, rootDir, "projects/app")
	writeFile(t, rootDir, "My/precious.txt", "precious\n")

	// --backup-dir <root>/My Backup --dry-run, without quotes
	cmd := exec.Command(os.Args[0],
		"--projects-dir", filepath.Join(rootDir, "projects"),
		"--backup-dir", filepath.Join(rootDir, "My"), "Backup", "--dry-run",
	)
	cmd.Env = append(os.Environ(), "GIT_LOCAL_BACKUP_TEST_CLI=1")
	output, err := cmd.CombinedOutput()

	assertFile(t, rootDir, "My/precious.txt", "precious\n")
	if err == nil {
		t.Fatalf("the CLI accepted a stray argument\n%s", output)
	}
}

func TestRunKeepsBackupWhenNoProjectsAreFound(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	mkdirAll(t, filepath.Join(rootDir, "projects"))
	writeFile(t, rootDir, "backup/app/file.txt", "file\n")

	output, err := runForTest(testConfig(rootDir))

	assertFile(t, rootDir, "backup/app/file.txt", "file\n")
	if err == nil {
		t.Fatalf("run returned nil error without any projects\n%s", output)
	}
}

func TestRunRequiresParentOfBackupDir(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	newProject(t, rootDir, "projects/app")

	// For example, the mount point of a disk that isn't connected.
	cfg := testConfig(rootDir)
	cfg.backupPath = filepath.Join(rootDir, "unmounted", "backup")

	if output, err := runForTest(cfg); err == nil {
		t.Fatalf("run returned nil error for a missing backup disk\n%s", output)
	}
	assertMissing(t, rootDir, "unmounted")
}

func TestRunSupportsLinkedBackupDir(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	newProject(t, rootDir, "projects/app")
	writeFile(t, rootDir, "real/app/stale.txt", "stale\n")
	linkDir(t, filepath.Join(rootDir, "real"), filepath.Join(rootDir, "backup"))

	if output, err := runForTest(testConfig(rootDir)); err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}
	assertFile(t, rootDir, "real/app/file.txt", "file\n")
	assertMissing(t, rootDir, "real/app/stale.txt")
}

func TestValidateConfiguredPathsFollowsLinks(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	projectsDir := filepath.Join(rootDir, "projects")
	mkdirAll(t, filepath.Join(projectsDir, "inner"))
	linkDir(t, projectsDir, filepath.Join(rootDir, "same"))
	linkDir(t, filepath.Join(projectsDir, "inner"), filepath.Join(rootDir, "inside"))
	linkDir(t, rootDir, filepath.Join(rootDir, "outside"))

	for _, name := range []string{"same", "same/new", "inside", "inside/new", "outside"} {
		if err := validateConfiguredPaths(projectsDir, filepath.Join(rootDir, name)); err == nil {
			t.Errorf("validateConfiguredPaths accepted the overlapping link %q", name)
		}
	}
}

func TestRunDoesNotUseParentRepositoryOfBrokenProject(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	git(t, "", "init", rootDir)
	newProject(t, rootDir, "projects/app")
	mkdirAll(t, filepath.Join(rootDir, "projects", "broken", ".git"))
	writeFile(t, rootDir, "projects/broken/file.txt", "file\n")
	writeFile(t, rootDir, "backup/broken/file.txt", "backup\n")

	output, err := runForTest(testConfig(rootDir))

	assertFile(t, rootDir, "backup/broken/file.txt", "backup\n")
	assertFile(t, rootDir, "backup/app/file.txt", "file\n")
	if err == nil || !strings.Contains(output, "broken") {
		t.Fatalf("the broken project wasn't reported: %v\n%s", err, output)
	}
}

// Not parallel, because it changes the environment.
func TestGitFilesToBackupIgnoresGitEnvironment(t *testing.T) {
	rootDir := t.TempDir()
	otherDir := newProject(t, rootDir, "other")
	projectDir := newProject(t, rootDir, "app")
	git(t, projectDir, "add", ".")
	configureGitUser(t, projectDir)
	git(t, projectDir, "commit", "-m", "clean")

	// Set by git when it runs the tool from a hook.
	t.Setenv("GIT_DIR", filepath.Join(otherDir, ".git"))

	if files := gitFilesToBackupOrFail(t, projectDir); len(files) != 0 {
		t.Fatalf("files = %#v, want none", files)
	}
}

func TestGitFilesToBackupIncludesMergeResolutions(t *testing.T) {
	t.Parallel()
	projectDir := newPushedProject(t)
	git(t, projectDir, "config", "log.showSignature", "true")

	for _, branch := range []string{"one", "two"} {
		git(t, projectDir, "checkout", "-b", branch, "main")
		writeFile(t, projectDir, "base.txt", branch+"\n")
		git(t, projectDir, "commit", "-am", branch)
		git(t, projectDir, "push", "origin", branch)
	}

	// Both sides are pushed; only the conflict resolution is local.
	git(t, projectDir, "checkout", "-b", "local", "one")
	cmd := exec.Command("git", "merge", "two")
	cmd.Dir = projectDir
	if output, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected a merge conflict\n%s", output)
	}
	writeFile(t, projectDir, "base.txt", "resolved\n")
	git(t, projectDir, "commit", "-am", "merge")

	assertGitFiles(t, projectDir, "base.txt")
}

func TestGitFilesToBackupLooksPastLocalUpstream(t *testing.T) {
	t.Parallel()
	projectDir := newPushedProject(t)
	writeFile(t, projectDir, "main.txt", "main\n")
	git(t, projectDir, "add", ".")
	git(t, projectDir, "commit", "-m", "not pushed")

	for _, branch := range []string{"feature", "nested/feature"} {
		git(t, projectDir, "checkout", "-b", branch, "--track")
		assertGitFiles(t, projectDir, "main.txt")
	}
}

func TestGitFilesToBackupHandlesUnrelatedUpstream(t *testing.T) {
	t.Parallel()
	projectDir := newPushedProject(t)
	git(t, projectDir, "config", "log.showRoot", "false")
	git(t, projectDir, "checkout", "--orphan", "rewrite")
	git(t, projectDir, "commit", "-m", "new root")
	git(t, projectDir, "branch", "--set-upstream-to", "origin/main")

	assertGitFiles(t, projectDir, "base.txt")
}

func TestRunHandlesDirectoryReplacedByFile(t *testing.T) {
	t.Parallel()
	projectDir := newPushedProject(t)
	rootDir := filepath.Dir(filepath.Dir(projectDir))
	writeFile(t, projectDir, "item/file.txt", "file\n")
	git(t, projectDir, "add", ".")
	git(t, projectDir, "commit", "-m", "not pushed")

	cfg := testConfig(rootDir)
	if output, err := runForTest(cfg); err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}
	assertFile(t, rootDir, "backup/app/item/file.txt", "file\n")

	if err := os.RemoveAll(filepath.Join(projectDir, "item")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, projectDir, "item", "now a file\n")

	if output, err := runForTest(cfg); err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}
	assertFile(t, rootDir, "backup/app/item", "now a file\n")
}

func TestRunKeepsBackupOfUnreadableDirectory(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	projectDir := newProject(t, rootDir, "projects/app")
	writeFile(t, projectDir, "private/file.txt", "file\n")

	cfg := testConfig(rootDir)
	if output, err := runForTest(cfg); err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}

	denyReading(t, filepath.Join(projectDir, "private"))
	writeFile(t, projectDir, "file.txt", "still backed up\n")

	// git only prints a warning for this, and exits successfully.
	output, _ := runForTest(cfg)
	assertFile(t, rootDir, "backup/app/private/file.txt", "file\n")
	assertFile(t, rootDir, "backup/app/file.txt", "still backed up\n")
	if !strings.Contains(output, "private") {
		t.Fatalf("the unreadable directory wasn't reported\n%s", output)
	}
}

func TestRunHandlesLongFileNames(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	projectDir := newProject(t, rootDir, "projects/app")
	name := strings.Repeat("n", 250)
	writeFile(t, projectDir, name, "long\n")

	if output, err := runForTest(testConfig(rootDir)); err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}
	assertFile(t, rootDir, "backup/app/"+name, "long\n")
}

func TestRunReportsNestedRepositories(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	newProject(t, rootDir, "projects/app/nested")
	newProject(t, rootDir, "projects/app")

	output, err := runForTest(testConfig(rootDir))
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, output)
	}
	if !strings.Contains(output, "nested") {
		t.Fatalf("the nested repository wasn't reported\n%s", output)
	}
}

func TestRunRefusesToOverlap(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	newProject(t, rootDir, "projects/app")
	cfg := testConfig(rootDir)
	cfg.lockDir = filepath.Join(rootDir, "locks")

	unlock, err := lockBackup(cfg.lockDir, cfg.backupPath)
	if err != nil {
		t.Fatal(err)
	}

	if output, err := runForTest(cfg); !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("err = %v, want errAlreadyRunning\n%s", err, output)
	}
	assertMissing(t, rootDir, "backup")

	// Previews don't change anything, so they are always allowed.
	cfg.dryRun = true
	if output, err := runForTest(cfg); err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, output)
	}

	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	cfg.dryRun = false
	if output, err := runForTest(cfg); err != nil {
		t.Fatalf("run failed after unlocking: %v\n%s", err, output)
	}
	assertFile(t, rootDir, "backup/app/file.txt", "file\n")
}

func TestCopyFilePreservesMetadata(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	srcPath := filepath.Join(rootDir, "secret")
	dstPath := filepath.Join(rootDir, "backup", "secret")
	writeFile(t, rootDir, "secret", "secret\n")
	if err := os.Chmod(srcPath, 0600); err != nil {
		t.Fatal(err)
	}

	if err := copyFile(srcPath, dstPath); err != nil {
		t.Fatal(err)
	}

	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	dstInfo, err := os.Stat(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if dstInfo.Mode() != srcInfo.Mode() || !dstInfo.ModTime().Equal(srcInfo.ModTime()) {
		t.Fatalf("mode, time = %v, %v, want %v, %v", dstInfo.Mode(), dstInfo.ModTime(), srcInfo.Mode(), srcInfo.ModTime())
	}
}

// newProject creates a repository without commits, containing an untracked file.txt.
func newProject(t *testing.T, rootDir, name string) string {
	t.Helper()

	projectDir := filepath.Join(rootDir, filepath.FromSlash(name))
	git(t, "", "init", "-b", "main", projectDir)
	writeFile(t, projectDir, "file.txt", "file\n")

	return projectDir
}

// newPushedProject creates <root>/projects/app with a base.txt that is pushed to origin/main.
func newPushedProject(t *testing.T) string {
	t.Helper()

	rootDir := t.TempDir()
	remoteDir := filepath.Join(rootDir, "remote.git")
	projectDir := filepath.Join(rootDir, "projects", "app")
	git(t, "", "init", "--bare", "-b", "main", remoteDir)
	git(t, "", "init", "-b", "main", projectDir)
	configureGitUser(t, projectDir)
	writeFile(t, projectDir, "base.txt", "base\n")
	git(t, projectDir, "add", ".")
	git(t, projectDir, "commit", "-m", "base")
	git(t, projectDir, "remote", "add", "origin", remoteDir)
	git(t, projectDir, "push", "-u", "origin", "main")

	return projectDir
}

func testConfig(rootDir string) config {
	return config{
		projectsPath: filepath.Join(rootDir, "projects"),
		backupPath:   filepath.Join(rootDir, "backup"),
		remoteName:   "origin",
	}
}

func assertGitFiles(t *testing.T, projectDir string, want ...string) {
	t.Helper()

	files := gitFilesToBackupOrFail(t, projectDir)
	slices.Sort(want)
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %#v, want %#v", files, want)
	}
}

// linkDir creates a symlink, or a junction on Windows, where symlinks need extra privileges.
func linkDir(t *testing.T, target, link string) {
	t.Helper()

	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return
	}

	if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink failed: %v\n%s", err, output)
	}
}

func denyReading(t *testing.T, dir string) {
	t.Helper()

	if runtime.GOOS != "windows" {
		if os.Geteuid() == 0 {
			t.Skip("root can read everything")
		}
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0755) })
		return
	}

	// *S-1-1-0 is "Everyone" in every display language.
	if output, err := exec.Command("icacls", dir, "/deny", "*S-1-1-0:(RD)").CombinedOutput(); err != nil {
		t.Fatalf("icacls failed: %v\n%s", err, output)
	}
	t.Cleanup(func() { exec.Command("icacls", dir, "/remove:d", "*S-1-1-0").Run() })
}
