package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const VERSION = "1.5"

// Stops a stuck git command (e.g. on an unresponsive network drive) from blocking all future runs.
const gitTimeout = 10 * time.Minute

const (
	tempFilePrefix = ".git-local-backup-"
	tempFileSuffix = ".tmp"
)

var errAlreadyRunning = errors.New("another backup to the same directory is still running")

//#region Define CLI flags

type forceIncludedFiles []string

func (fileNames *forceIncludedFiles) String() string {
	return fmt.Sprintf("%s", *fileNames)
}

func (fileNames *forceIncludedFiles) Set(value string) error {
	normalizedPath, err := normalizeForceInclude(value)
	if err != nil {
		return err
	}

	*fileNames = append(*fileNames, normalizedPath)

	return nil
}

type StringSet map[string]struct{}

var (
	projectsPath          = flag.String("projects-dir", "", "Path to the projects directory (required)")
	backupPath            = flag.String("backup-dir", "", "Path to an empty backup directory (required)\nOtherwise, existing files may be removed from that directory.")
	remoteBranch          = flag.String("remote-branch", "origin", "Remote name")
	dryRun                = flag.Bool("dry-run", false, "Preview changes without modifying the backup directory")
	noTrash               = flag.Bool("no-trash", false, "Permanently delete the removed backups instead of moving them to the system trash")
	forceIncludedRelPaths forceIncludedFiles
)

func init() {
	flag.Var(&forceIncludedRelPaths, "force-include", "Always include a git ignored `file/directory` like \".git\".\nCan be specified multiple times to include multiple items.")

	flag.Usage = func() {
		message := `Git Local Backup v%s

A tool for copying local files from Git projects to a cloud drive or a backup disk for safekeeping.
It copies only the files that have been modified since the last backup, including:

  - Committed files that are not yet pushed to the remote repository
  - Working and staged files that are not yet committed
  - Files that are not yet tracked by "git add"
  - Any .gitignored file included via "--force-include" flag
  ... basically every unpushed file that can be lost during an incident.

Usage: %v [FLAGS] --projects-dir "<path>" --backup-dir "<path>"

> Use either - or -- for flags. They are equivalent.

Flags:

`
		w := flag.CommandLine.Output()
		fmt.Fprintf(w, message, VERSION, filepath.Base(os.Args[0]))
		flag.PrintDefaults()
		fmt.Fprintf(w, "\nVisit https://github.com/ni554n/git-local-backup for scheduling instructions.\n")
	}
}

//#endregion Define CLI flags

func main() {
	flag.Parse()

	// The flag package stops at the first stray argument, silently dropping the flags after it.
	// An unquoted path with spaces would lose --dry-run and point to the wrong directory.
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected argument %q. Paths with spaces must be quoted.\n", flag.Arg(0))
		os.Exit(2)
	}

	if *projectsPath == "" || *backupPath == "" {
		flag.Usage()
		os.Exit(2)
	}

	cfg := config{
		remoteName:    *remoteBranch,
		forceIncludes: forceIncludedRelPaths,
		dryRun:        *dryRun,
		stdout:        os.Stdout,
		stderr:        os.Stderr,
	}

	if !*noTrash {
		cfg.moveToTrash = moveToSystemTrash
	}

	var err error
	if cfg.projectsPath, err = expandHome(*projectsPath); err != nil {
		fatal(err)
	}
	if cfg.backupPath, err = expandHome(*backupPath); err != nil {
		fatal(err)
	}

	if _, err := exec.LookPath("git"); err != nil {
		fatal(err)
	}

	if err := run(cfg); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "Error:", err)
	os.Exit(1)
}

type config struct {
	projectsPath  string
	backupPath    string
	remoteName    string
	forceIncludes []string
	dryRun        bool
	// Moves a file or a directory to the trash, or leaves it in place and returns an error.
	// If nil, removed backups are deleted permanently.
	moveToTrash func(path string) error
	// Where the lock files are stored. Defaults to the user's cache directory.
	lockDir string
	stdout  io.Writer
	stderr  io.Writer
}

// projectScan is the result of scanning a single project directory.
type projectScan struct {
	name string
	// Project-relative paths of the files that should be in the backup.
	files []string
	// Project-relative paths whose existing backups must be kept untouched,
	// because they couldn't be read this time. "." protects the whole project.
	keep     []string
	warnings []string
	err      error
}

// run synchronizes the backup directory with the backup-worthy files of every
// git project. It returns an error if any operation failed; failures are
// reported as they happen and don't stop the rest of the backup.
func run(cfg config) error {
	failures := 0
	reportError := func(err error) {
		failures++
		fmt.Fprintln(cfg.stderr, "Error:", err)
	}

	var err error
	if cfg.projectsPath, err = filepath.Abs(cfg.projectsPath); err != nil {
		return err
	}
	if cfg.backupPath, err = filepath.Abs(cfg.backupPath); err != nil {
		return err
	}
	if err := validateConfiguredPaths(cfg.projectsPath, cfg.backupPath); err != nil {
		return err
	}

	// Overlapping runs would delete each other's temporary files.
	if !cfg.dryRun {
		unlock, err := lockBackup(cfg.lockDir, cfg.backupPath)
		if errors.Is(err, errAlreadyRunning) {
			return err
		} else if err != nil {
			fmt.Fprintln(cfg.stderr, "Warning: running without a lock:", err)
		} else {
			defer unlock()
		}
	}

	backedUpDirRelPaths, backedUpFiles, readErrs, err := readBackupDir(cfg.backupPath)
	if err != nil {
		return err
	}
	for _, err := range readErrs {
		reportError(err)
	}

	scans, err := scanProjects(cfg.projectsPath, cfg.remoteName, cfg.forceIncludes)
	if err != nil {
		return err
	}

	// Most likely a wrong path or a disconnected disk. Going on would delete the whole backup.
	if len(scans) == 0 {
		return fmt.Errorf("no Git projects found directly inside %s; the backup is left untouched", cfg.projectsPath)
	}

	// Backup-relative paths of the source files that will be in the backup.
	wantedFiles := make(map[string]fs.FileInfo)
	projectNames := make(StringSet)
	// Backup-relative paths that must not be deleted from the backup.
	keptPaths := make(StringSet)

	for _, scan := range scans {
		projectNames[scan.name] = struct{}{}

		for _, warning := range scan.warnings {
			fmt.Fprintf(cfg.stderr, "Warning: %s: %s\n", scan.name, warning)
		}

		if scan.err != nil {
			reportError(fmt.Errorf("%s: %w (its existing backup is kept as is)", scan.name, scan.err))
		}

		for _, keepPath := range scan.keep {
			keptPaths[filepath.Join(scan.name, keepPath)] = struct{}{}
		}

		for _, file := range scan.files {
			relPath := filepath.Join(scan.name, file)

			info, err := os.Stat(filepath.Join(cfg.projectsPath, relPath))
			if err != nil {
				// Deleted files can appear in the git change list; their backups are removed.
				if !isMissing(err) {
					reportError(err)
					keptPaths[relPath] = struct{}{}
				}
				continue
			}

			// Skip directories such as submodules or nested repositories, sockets, etc.
			if !isFile(info) {
				continue
			}

			wantedFiles[relPath] = info
		}
	}

	if cfg.dryRun {
		fmt.Fprintln(cfg.stdout, "Simulating changes to backup directory:")
		fmt.Fprintln(cfg.stdout)
	}

	//#region Remove files from the backup that are no longer needed

	// Deleting before copying lets a path switch between being a file and a directory.
	staleFiles := []string{}
	for relPath := range backedUpFiles {
		if _, ok := wantedFiles[relPath]; ok || isKept(relPath, keptPaths) {
			continue
		}

		staleFiles = append(staleFiles, relPath)
	}
	sort.Strings(staleFiles)

	// Dirs that will still hold files
	occupiedDirs := make(StringSet)
	markAncestors := func(relPath string) {
		for dir := filepath.Dir(relPath); dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
			if _, ok := occupiedDirs[dir]; ok {
				return
			}
			occupiedDirs[dir] = struct{}{}
		}
	}
	for relPath := range wantedFiles {
		markAncestors(relPath)
	}
	for relPath := range keptPaths {
		occupiedDirs[relPath] = struct{}{}
		markAncestors(relPath)
	}

	trashFiles := []string{}
	for _, relPath := range staleFiles {
		useTrash := cfg.moveToTrash != nil && !isDisposable(cfg, relPath, backedUpFiles[relPath], projectNames)

		if cfg.dryRun {
			if useTrash {
				fmt.Fprintln(cfg.stdout, "-", relPath, "(to trash)")
			} else {
				fmt.Fprintln(cfg.stdout, "-", relPath)
			}
		} else if useTrash {
			trashFiles = append(trashFiles, relPath)
		} else if err := removeFile(filepath.Join(cfg.backupPath, relPath)); err != nil {
			reportError(err)
		}
	}

	// Moving whole dirs is only safe if all of their contents are known.
	trashItems := trashFiles
	if len(readErrs) == 0 {
		trashItems = groupByRemovedDir(trashFiles, occupiedDirs)
	}

	var trashErr error
	keptItems := 0
	for _, relPath := range trashItems {
		if err := cfg.moveToTrash(filepath.Join(cfg.backupPath, relPath)); err != nil {
			keptItems++
			if trashErr == nil {
				trashErr = err
			}
		}
	}
	// Not every disk has a trash, so this isn't a failure. Nothing is lost.
	if trashErr != nil {
		fmt.Fprintf(cfg.stderr, "Warning: kept %d removed item(s) in the backup, because they couldn't be moved to the system trash "+
			"(use --no-trash to delete them permanently): %s\n", keptItems, trashErr)
	}

	//#endregion Remove files from the backup that are no longer needed

	//#region Cleanup empty dirs

	if !cfg.dryRun {
		// WalkDir visits parents before children, so reverse order removes children first.
		for i := len(backedUpDirRelPaths) - 1; i >= 0; i-- {
			relPath := backedUpDirRelPaths[i]
			if _, ok := occupiedDirs[relPath]; ok || isKept(relPath, keptPaths) {
				continue
			}

			if err := removeEmptyDir(filepath.Join(cfg.backupPath, relPath)); err != nil {
				reportError(err)
			}
		}
	}

	//#endregion Cleanup empty dirs

	//#region Copy new and changed files

	wantedRelPaths := make([]string, 0, len(wantedFiles))
	for relPath := range wantedFiles {
		wantedRelPaths = append(wantedRelPaths, relPath)
	}
	sort.Strings(wantedRelPaths)

	for _, relPath := range wantedRelPaths {
		srcPath := filepath.Join(cfg.projectsPath, relPath)
		dstPath := filepath.Join(cfg.backupPath, relPath)
		srcInfo := wantedFiles[relPath]

		if dstInfo, ok := backedUpFiles[relPath]; ok && isUpToDate(srcPath, srcInfo, dstPath, dstInfo, !cfg.dryRun) {
			continue
		}

		if cfg.dryRun {
			fmt.Fprintln(cfg.stdout, "+", relPath)
		} else if err := copyFile(srcPath, dstPath); err != nil {
			// Not a failure if the file was deleted in the meantime.
			if _, statErr := os.Stat(srcPath); !isMissing(statErr) {
				reportError(err)
			}
		}
	}

	//#endregion Copy new and changed files

	if failures > 0 {
		return fmt.Errorf("%d error(s) occurred during the backup", failures)
	}

	return nil
}

// isDisposable reports whether removing a backup file permanently can't lose anything. Otherwise, it should go
// to the trash: its source was deleted, or has different contents now (e.g. the changes were discarded).
func isDisposable(cfg config, relPath string, backupInfo fs.FileInfo, projectNames StringSet) bool {
	name := filepath.Base(relPath)
	if strings.HasPrefix(name, tempFilePrefix) && strings.HasSuffix(name, tempFileSuffix) {
		return true
	}

	// Git constantly replaces its internal files. They only matter if the whole repository is gone.
	parts := strings.SplitN(relPath, string(filepath.Separator), 3)
	if _, ok := projectNames[parts[0]]; ok && len(parts) == 3 && parts[1] == ".git" {
		return true
	}

	// For example, the file was pushed.
	srcPath := filepath.Join(cfg.projectsPath, relPath)
	srcInfo, err := os.Stat(srcPath)

	return err == nil && isFile(srcInfo) &&
		isUpToDate(srcPath, srcInfo, filepath.Join(cfg.backupPath, relPath), backupInfo, false)
}

// groupByRemovedDir replaces the files with their topmost dirs that won't hold any files anymore,
// so that a removed project ends up in the trash as a single item. The files must be sorted.
func groupByRemovedDir(files []string, occupiedDirs StringSet) []string {
	items := []string{}
	seen := make(StringSet)

	for _, item := range files {
		for {
			dir := filepath.Dir(item)
			if _, ok := occupiedDirs[dir]; ok || dir == "." {
				break
			}
			item = dir
		}

		if _, ok := seen[item]; !ok {
			seen[item] = struct{}{}
			items = append(items, item)
		}
	}

	return items
}

// readBackupDir lists every directory and file in the backup directory, relative to it.
// A missing backup directory is treated as empty, but its parent must exist: otherwise the backup
// of a disconnected disk would end up in its mount point.
// Unreadable subdirectories are reported in the error list, and their files are left out.
func readBackupDir(backupPath string) ([]string, map[string]fs.FileInfo, []error, error) {
	dirRelPaths := []string{}
	files := make(map[string]fs.FileInfo)
	errs := []error{}

	// Reading the entries, instead of walking the root, also works if the root is a link.
	entries, err := os.ReadDir(backupPath)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(filepath.Dir(backupPath)); err != nil {
			return nil, nil, nil, fmt.Errorf("the parent of the backup directory must exist: %w", err)
		}
		return dirRelPaths, files, errs, nil
	} else if err != nil {
		return nil, nil, nil, err
	}

	visit := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		relPath, err := filepath.Rel(backupPath, path)
		if err != nil {
			return err
		}

		if entry.IsDir() {
			dirRelPaths = append(dirRelPaths, relPath)
			return nil
		}

		info, err := entry.Info()
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			return nil
		}
		files[relPath] = info

		return nil
	}

	for _, entry := range entries {
		if err := filepath.WalkDir(filepath.Join(backupPath, entry.Name()), visit); err != nil {
			return nil, nil, nil, err
		}
	}

	return dirRelPaths, files, errs, nil
}

// lockBackup prevents concurrent runs for the same backup directory.
// The OS releases the lock if the process dies.
func lockBackup(lockDir, backupPath string) (unlock func() error, err error) {
	if lockDir == "" {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		lockDir = filepath.Join(cacheDir, "git-local-backup")
	}

	if err := os.MkdirAll(lockDir, 0700); err != nil {
		return nil, err
	}

	key := resolveLinks(backupPath, maxLinkDepth)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}

	return lockFile(filepath.Join(lockDir, fmt.Sprintf("%x.lock", sha256.Sum256([]byte(key)))))
}

// scanProjects finds the files to back up in every git project directly inside projectsPath.
// Projects are scanned concurrently; the results keep the directory order.
func scanProjects(projectsPath, remoteName string, forceIncludes []string) ([]projectScan, error) {
	entries, err := os.ReadDir(projectsPath)
	if err != nil {
		return nil, err
	}

	projectNames := []string{}
	for _, entry := range entries {
		if entry.IsDir() {
			projectNames = append(projectNames, entry.Name())
		}
	}

	scans := make([]projectScan, len(projectNames))
	isProject := make([]bool, len(projectNames))

	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(runtime.NumCPU(), len(projectNames)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				scans[i], isProject[i] = scanProject(projectsPath, projectNames[i], remoteName, forceIncludes)
			}
		}()
	}
	for i := range projectNames {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	projects := make([]projectScan, 0, len(scans))
	for i, scan := range scans {
		if isProject[i] {
			projects = append(projects, scan)
		}
	}

	return projects, nil
}

// scanProject returns the files to back up for one project directory,
// and false if the directory isn't a git project.
func scanProject(projectsPath, name, remoteName string, forceIncludes []string) (projectScan, bool) {
	scan := projectScan{name: name}
	projectDirPath := filepath.Join(projectsPath, name)

	// Skip over non-git projects
	if _, err := os.Stat(filepath.Join(projectDirPath, ".git")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return scan, false
		}

		scan.err = err
		scan.keep = []string{"."}
		return scan, true
	}

	gitFiles, err := gitFilesToBackup(projectDirPath, remoteName)
	if err != nil {
		scan.err = err
		scan.keep = []string{"."}
		return scan, true
	}
	scan.warnings = append(scan.warnings, gitFiles.warnings...)
	if gitFiles.incomplete {
		scan.keep = append(scan.keep, ".")
	}

	files := make(StringSet, len(gitFiles.files))
	for _, file := range gitFiles.files {
		files[file] = struct{}{}
	}

	for _, forceIncludedRelPath := range forceIncludes {
		forceIncludedPath := filepath.Join(projectDirPath, forceIncludedRelPath)

		err := filepath.WalkDir(forceIncludedPath, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}

				// Keep the existing backup of what couldn't be read, and carry on with the rest.
				if relPath, relErr := filepath.Rel(projectDirPath, path); relErr == nil {
					scan.keep = append(scan.keep, relPath)
				}
				scan.warnings = append(scan.warnings, err.Error())

				if entry != nil && entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}

			if entry.IsDir() {
				return nil
			}

			relPath, err := filepath.Rel(projectDirPath, path)
			if err != nil {
				return err
			}
			files[relPath] = struct{}{}

			return nil
		})
		if err != nil {
			scan.warnings = append(scan.warnings, err.Error())
		}
	}

	scan.files = sortedSetValues(files)

	return scan, true
}

func isKept(relPath string, keptPaths StringSet) bool {
	if len(keptPaths) == 0 {
		return false
	}

	for path := relPath; ; path = filepath.Dir(path) {
		if _, ok := keptPaths[path]; ok {
			return true
		}

		if path == "." || path == string(filepath.Separator) {
			return false
		}
	}
}

func expandHome(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	if path == "~" {
		return homeDir, nil
	}

	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(homeDir, path[2:]), nil
	}

	return path, nil
}

func validateConfiguredPaths(projectsPath, backupPath string) error {
	projectsAbsPath, err := filepath.Abs(projectsPath)
	if err != nil {
		return err
	}

	backupAbsPath, err := filepath.Abs(backupPath)
	if err != nil {
		return err
	}

	// Links must not hide an overlap.
	projectsAbsPath = resolveLinks(projectsAbsPath, maxLinkDepth)
	backupAbsPath = resolveLinks(backupAbsPath, maxLinkDepth)

	if samePath(projectsAbsPath, backupAbsPath) {
		return fmt.Errorf("backup directory must be different from projects directory")
	}

	if pathWithin(backupAbsPath, projectsAbsPath) {
		return fmt.Errorf("backup directory must not be inside projects directory")
	}

	if pathWithin(projectsAbsPath, backupAbsPath) {
		return fmt.Errorf("projects directory must not be inside backup directory")
	}

	return nil
}

const maxLinkDepth = 40

// resolveLinks resolves the symlinks and Windows junctions in every existing part of an absolute path.
// Unlike filepath.EvalSymlinks, it supports junctions and paths that don't exist yet.
func resolveLinks(path string, depth int) string {
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	path = filepath.Join(resolveLinks(parent, depth), filepath.Base(path))

	target, err := os.Readlink(path)
	if err != nil || depth == 0 {
		return path
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}

	return resolveLinks(target, depth-1)
}

func samePath(firstPath, secondPath string) bool {
	firstPath = filepath.Clean(firstPath)
	secondPath = filepath.Clean(secondPath)

	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(firstPath, secondPath)
	}

	return firstPath == secondPath
}

func pathWithin(childPath, parentPath string) bool {
	// filepath.Rel is case-insensitive on Windows only.
	if runtime.GOOS == "darwin" {
		childPath = strings.ToLower(childPath)
		parentPath = strings.ToLower(parentPath)
	}

	relPath, err := filepath.Rel(filepath.Clean(parentPath), filepath.Clean(childPath))
	if err != nil {
		return false
	}

	return relPath != "." &&
		relPath != ".." &&
		!strings.HasPrefix(relPath, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(relPath)
}

func normalizeForceInclude(path string) (string, error) {
	normalizedPath := filepath.Clean(filepath.FromSlash(strings.TrimSpace(path)))

	if normalizedPath == "." || normalizedPath == "" {
		return "", fmt.Errorf("force-include path cannot be empty")
	}

	if filepath.IsAbs(normalizedPath) || filepath.VolumeName(normalizedPath) != "" || strings.HasPrefix(normalizedPath, string(filepath.Separator)) {
		return "", fmt.Errorf("force-include path must be relative: %s", path)
	}

	if normalizedPath == ".." || strings.HasPrefix(normalizedPath, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("force-include path must stay inside each project: %s", path)
	}

	return normalizedPath, nil
}

//#region Git

type gitFiles struct {
	// Repo-relative paths, in OS format and sorted.
	files    []string
	warnings []string
	// Some directories couldn't be read, so files missing from the list may still exist.
	incomplete bool
}

// branchStatus is the branch information reported by `git status --branch --porcelain=v2`.
type branchStatus struct {
	// The branch has no commits yet.
	initial bool
	// Set only if an upstream is configured and its remote-tracking ref exists.
	hasUpstream bool
	ahead       int
	// Untracked repositories inside this one. Git doesn't look into them.
	nestedRepos []string
}

// gitFilesToBackup lists the files of a repository that exist only locally:
// untracked, modified and staged files, and the files changed by unpushed commits.
func gitFilesToBackup(projectDirPath, remoteName string) (gitFiles, error) {
	result := gitFiles{}
	includedFiles := make(StringSet)

	// A single status call covers untracked, modified and staged files, plus the upstream state.
	statusStdout, statusStderr, err := runGitWithStderr(projectDirPath,
		"status", "--porcelain=v2", "--branch", "-z",
		"--untracked-files=all", "--ignore-submodules=all", "--no-renames",
	)
	if err != nil {
		return result, err
	}

	// Git skips unreadable directories with a warning and still succeeds.
	for _, line := range strings.Split(statusStderr, "\n") {
		if strings.Contains(line, "could not open directory") {
			result.incomplete = true
			result.warnings = append(result.warnings, strings.TrimPrefix(strings.TrimSpace(line), "warning: "))
		}
	}

	branch := parseGitStatus(includedFiles, statusStdout)

	for _, nestedRepo := range branch.nestedRepos {
		result.warnings = append(result.warnings, fmt.Sprintf("nested repository %q is not backed up", nestedRepo))
	}

	// The upstream can also be a local branch, which says nothing about what is pushed.
	if branch.hasUpstream {
		upstreamRef, err := runGit(projectDirPath, "rev-parse", "--symbolic-full-name", "@{upstream}")
		if err != nil {
			return result, err
		}
		branch.hasUpstream = bytes.HasPrefix(upstreamRef, []byte("refs/remotes/"))
	}

	switch {
	case branch.initial:
		// No commits, so nothing can be unpushed.

	case branch.hasUpstream:
		if branch.ahead > 0 {
			// Files changed since the merge base of HEAD and its upstream.
			stdout, err := runGit(projectDirPath, "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "@{upstream}...HEAD")
			if err != nil {
				// There is no merge base if the histories are unrelated.
				stdout, err = filesOfCommits(projectDirPath, "HEAD", "--not", "@{upstream}")
			}
			if err != nil {
				return result, err
			}
			addGitOutputFiles(includedFiles, stdout)
		}

	case remoteName == "":
		result.warnings = append(result.warnings, "no upstream configured; committed files are not backed up")

	default:
		// No usable upstream (a new local branch, a detached HEAD, or a deleted remote branch):
		// back up the files changed by the commits that aren't on the remote at all.
		refsStdout, err := runGit(projectDirPath, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/"+remoteName)
		if err != nil {
			return result, err
		}

		if len(bytes.TrimSpace(refsStdout)) == 0 {
			result.warnings = append(result.warnings, fmt.Sprintf("no upstream configured and remote %q has no branches; committed files are not backed up", remoteName))
			break
		}

		stdout, err := filesOfCommits(projectDirPath, "HEAD", "--not", "--remotes="+remoteName)
		if err != nil {
			return result, err
		}
		addGitOutputFiles(includedFiles, stdout)
	}

	result.files = sortedSetValues(includedFiles)

	return result, nil
}

// filesOfCommits lists the NUL-separated files changed by the given revisions.
func filesOfCommits(projectDirPath string, revisions ...string) ([]byte, error) {
	args := []string{
		// Don't let the user's config alter the output.
		"-c", "log.showRoot=true", "-c", "log.showSignature=false",
		// -c lists the files of a merge that differ from all of its parents, i.e. the conflict resolutions.
		"log", "-c", "--format=", "--name-only", "-z", "--no-renames",
	}

	return runGit(projectDirPath, append(args, revisions...)...)
}

// parseGitStatus adds the existing changed files from `git status --porcelain=v2 --branch -z`
// output to files, and returns the branch information.
// See https://git-scm.com/docs/git-status#_porcelain_format_version_2
func parseGitStatus(files StringSet, stdout []byte) branchStatus {
	branch := branchStatus{}
	hasUpstreamName := false
	hasAheadBehind := false

	add := func(path string) {
		if path == "" {
			return
		}
		// Only untracked nested repositories are reported as directories.
		if strings.HasSuffix(path, "/") {
			branch.nestedRepos = append(branch.nestedRepos, path)
			return
		}
		files[filepath.FromSlash(path)] = struct{}{}
	}

	// The <sub> field is "N..." for regular entries and "S<c><m><u>" for submodules.
	isNotSubmodule := func(sub string) bool {
		return strings.HasPrefix(sub, "N")
	}

	// Whether an entry with the given XY status still exists in the working tree.
	existsInWorktree := func(xy string) bool {
		return len(xy) == 2 && xy[1] != 'D' && !(xy[0] == 'D' && xy[1] == '.')
	}

	entries := strings.Split(string(stdout), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 2 {
			continue
		}

		switch entry[0] {
		case '#':
			header := strings.TrimPrefix(entry, "# ")
			switch {
			case header == "branch.oid (initial)":
				branch.initial = true
			case strings.HasPrefix(header, "branch.upstream "):
				hasUpstreamName = true
			case strings.HasPrefix(header, "branch.ab "):
				// "branch.ab +<ahead> -<behind>", present only if the upstream ref exists.
				fields := strings.Fields(strings.TrimPrefix(header, "branch.ab "))
				if len(fields) == 2 {
					ahead, err := strconv.Atoi(strings.TrimPrefix(fields[0], "+"))
					if err == nil {
						hasAheadBehind = true
						branch.ahead = ahead
					}
				}
			}

		case '1':
			// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>
			fields := strings.SplitN(entry, " ", 9)
			if len(fields) == 9 && isNotSubmodule(fields[2]) && existsInWorktree(fields[1]) {
				add(fields[8])
			}

		case '2':
			// 2 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <X><score> <path> NUL <origPath>
			fields := strings.SplitN(entry, " ", 10)
			if len(fields) == 10 && isNotSubmodule(fields[2]) && existsInWorktree(fields[1]) {
				add(fields[9])
			}
			i++ // Skip the original path

		case 'u':
			// u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
			fields := strings.SplitN(entry, " ", 11)
			if len(fields) == 11 && isNotSubmodule(fields[2]) {
				add(fields[10])
			}

		case '?':
			add(entry[2:])
		}
	}

	branch.hasUpstream = hasUpstreamName && hasAheadBehind

	return branch
}

func runGit(dir string, args ...string) ([]byte, error) {
	stdout, _, err := runGitWithStderr(dir, args...)
	return stdout, err
}

func runGitWithStderr(dir string, args ...string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()

	// Avoid taking optional locks (e.g. index refresh) that could conflict with the user's git commands.
	commandArgs := []string{"--no-pager", "--no-optional-locks"}
	if runtime.GOOS == "windows" {
		// Otherwise, git skips the paths over 260 characters.
		commandArgs = append(commandArgs, "-c", "core.longpaths=true")
	}

	cmd := exec.CommandContext(ctx, "git", append(commandArgs, args...)...)
	cmd.Dir = dir
	cmd.Env = gitEnv(dir)
	// Don't wait for a background process that keeps the output open.
	cmd.WaitDelay = 10 * time.Second

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.Output()
	if ctx.Err() != nil {
		err = fmt.Errorf("timed out after %s", gitTimeout)
	}
	if err != nil {
		return nil, "", fmt.Errorf("git %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return stdout, stderr.String(), nil
}

// gitEnv returns the environment for running git in a project directory.
func gitEnv(projectDirPath string) []string {
	env := []string{}
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		switch strings.ToUpper(name) {
		// Set when running from a git hook or alias; these would redirect every command to that repository.
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX", "GIT_NAMESPACE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CEILING_DIRECTORIES":
			continue
		}
		env = append(env, variable)
	}

	return append(env,
		// If a project's .git is broken, fail instead of using a repository further up.
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(projectDirPath),
		// Never wait for a password.
		"GIT_TERMINAL_PROMPT=0",
		// Keep the messages parsable.
		"LC_ALL=C",
	)
}

// addGitOutputFiles adds the paths from NUL-separated (-z) git output to files.
func addGitOutputFiles(files StringSet, stdout []byte) {
	for _, path := range strings.Split(string(stdout), "\x00") {
		path = strings.Trim(path, "\n")
		if path == "" {
			continue
		}

		files[filepath.FromSlash(path)] = struct{}{}
	}
}

//#endregion Git

func sortedSetValues(values StringSet) []string {
	sortedValues := make([]string, 0, len(values))
	for value := range values {
		sortedValues = append(sortedValues, value)
	}

	sort.Strings(sortedValues)

	return sortedValues
}

//#region File operations

// isMissing reports whether the error means that the path doesn't exist,
// including when one of its parents is now a file.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// isFile reports whether the file has readable contents. Unlike IsRegular, it accepts irregular files,
// which is how Go reports the files managed by some cloud drives and filesystems on Windows.
func isFile(info fs.FileInfo) bool {
	return info.Mode().Type()&^fs.ModeIrregular == 0
}

// isUpToDate reports whether the backup file has the same content as the source file.
// Files with the same size and modification time are assumed to be identical, like rsync does.
// Otherwise, the contents are compared and, if refreshTime is set, a matching backup gets the
// source's modification time so that the next run can skip reading it.
func isUpToDate(srcPath string, srcInfo fs.FileInfo, dstPath string, dstInfo fs.FileInfo, refreshTime bool) bool {
	if !isFile(dstInfo) || srcInfo.Size() != dstInfo.Size() {
		return false
	}

	if srcInfo.ModTime().Equal(dstInfo.ModTime()) {
		return true
	}

	equal, err := sameContent(srcPath, dstPath)
	if err != nil || !equal {
		return false
	}

	if refreshTime {
		_ = os.Chtimes(dstPath, srcInfo.ModTime(), srcInfo.ModTime())
	}

	return true
}

func sameContent(firstPath, secondPath string) (bool, error) {
	firstFile, err := os.Open(firstPath)
	if err != nil {
		return false, err
	}
	defer firstFile.Close()

	secondFile, err := os.Open(secondPath)
	if err != nil {
		return false, err
	}
	defer secondFile.Close()

	const bufferSize = 64 * 1024
	firstBuffer := make([]byte, bufferSize)
	secondBuffer := make([]byte, bufferSize)

	for {
		firstN, firstErr := io.ReadFull(firstFile, firstBuffer)
		secondN, secondErr := io.ReadFull(secondFile, secondBuffer)

		if !bytes.Equal(firstBuffer[:firstN], secondBuffer[:secondN]) {
			return false, nil
		}

		firstEOF := errors.Is(firstErr, io.EOF) || errors.Is(firstErr, io.ErrUnexpectedEOF)
		secondEOF := errors.Is(secondErr, io.EOF) || errors.Is(secondErr, io.ErrUnexpectedEOF)

		if firstEOF || secondEOF {
			return firstEOF && secondEOF, nil
		}

		if firstErr != nil {
			return false, firstErr
		}
		if secondErr != nil {
			return false, secondErr
		}
	}
}

// copyFile copies srcPath to dstPath through a temporary file, so that an interrupted copy
// never leaves a truncated backup behind. The permissions (made writable for the owner, so that
// the backup can be updated or removed later) and the modification time are preserved if the
// backup's filesystem supports them.
func copyFile(srcPath, dstPath string) (err error) {
	sourceFile, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer sourceFile.Close()

	// Stat the opened file: a change during the copy gives it a newer mtime, so it's copied again next time.
	srcInfo, err := sourceFile.Stat()
	if err != nil {
		return err
	}

	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}

	tempFile, err := os.CreateTemp(dstDir, tempFilePrefix+"*"+tempFileSuffix)
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()

	defer func() {
		if err != nil {
			tempFile.Close()
			os.Remove(tempPath)
		}
	}()

	if _, err = io.Copy(tempFile, sourceFile); err != nil {
		return err
	}

	// Without this, a power loss could leave a file with the right size and time, but without its contents.
	// Some network filesystems don't support it.
	if err = tempFile.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
		return err
	}

	if err = tempFile.Close(); err != nil {
		return err
	}

	// Contents matter more than metadata: without the time, the contents get compared on the next run.
	_ = os.Chmod(tempPath, srcInfo.Mode().Perm()|0200)
	_ = os.Chtimes(tempPath, srcInfo.ModTime(), srcInfo.ModTime())

	err = retryLocked(dstPath, func() error { return os.Rename(tempPath, dstPath) })

	return err
}

func removeFile(path string) error {
	err := retryLocked(path, func() error { return os.Remove(path) })
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// removeEmptyDir removes a directory if it's empty, and ignores it otherwise.
func removeEmptyDir(path string) error {
	err := removeFile(path)
	if isDirNotEmpty(err) {
		return nil
	}

	return err
}

// retryLocked runs an operation that replaces or removes path. On Windows, it's retried after clearing
// the read-only flag of path, and a few more times in case an antivirus or a cloud drive has it open.
func retryLocked(path string, operation func() error) error {
	err := operation()
	for attempt := 0; attempt < 4 && isLocked(err); attempt++ {
		_ = os.Chmod(path, 0666)
		time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		err = operation()
	}

	return err
}

//#endregion File operations
