package main

import (
	"bytes"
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
)

const VERSION = "1.1"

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

	var err error
	if cfg.projectsPath, err = expandHome(*projectsPath); err != nil {
		fatal(err)
	}
	if cfg.backupPath, err = expandHome(*backupPath); err != nil {
		fatal(err)
	}

	if err := validateConfiguredPaths(cfg.projectsPath, cfg.backupPath); err != nil {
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
	stdout        io.Writer
	stderr        io.Writer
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

	backedUpDirRelPaths, backedUpFiles, err := readBackupDir(cfg.backupPath)
	if err != nil {
		return err
	}

	scans, err := scanProjects(cfg.projectsPath, cfg.remoteName, cfg.forceIncludes)
	if err != nil {
		return err
	}

	// Backup-relative paths of the source files that will be in the backup.
	wantedFiles := make(map[string]fs.FileInfo)
	// Backup-relative paths that must not be deleted from the backup.
	keptPaths := make(StringSet)

	for _, scan := range scans {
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
				if !errors.Is(err, fs.ErrNotExist) {
					reportError(err)
					keptPaths[relPath] = struct{}{}
				}
				continue
			}

			// Skip directories such as submodules or nested repositories, sockets, etc.
			if !info.Mode().IsRegular() {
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

	for _, relPath := range staleFiles {
		if cfg.dryRun {
			fmt.Fprintln(cfg.stdout, "-", relPath)
		} else if err := removeFile(filepath.Join(cfg.backupPath, relPath)); err != nil {
			reportError(err)
		}
	}

	//#endregion Remove files from the backup that are no longer needed

	//#region Cleanup empty dirs

	if !cfg.dryRun {
		// Dirs that will still hold files don't need a removal attempt.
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
			reportError(err)
		}
	}

	//#endregion Copy new and changed files

	if failures > 0 {
		return fmt.Errorf("%d error(s) occurred during the backup", failures)
	}

	return nil
}

// readBackupDir lists every directory and file in the backup directory, relative to it.
// A missing backup directory is treated as empty.
func readBackupDir(backupPath string) ([]string, map[string]fs.FileInfo, error) {
	dirRelPaths := []string{}
	files := make(map[string]fs.FileInfo)

	err := filepath.WalkDir(backupPath, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path == backupPath && errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipAll
			}
			return err
		}

		if path == backupPath {
			if !entry.IsDir() {
				return fmt.Errorf("backup path is not a directory: %s", backupPath)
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
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		files[relPath] = info

		return nil
	})

	return dirRelPaths, files, err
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

func samePath(firstPath, secondPath string) bool {
	firstPath = filepath.Clean(firstPath)
	secondPath = filepath.Clean(secondPath)

	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(firstPath, secondPath)
	}

	return firstPath == secondPath
}

func pathWithin(childPath, parentPath string) bool {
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
}

// branchStatus is the branch information reported by `git status --branch --porcelain=v2`.
type branchStatus struct {
	// The branch has no commits yet.
	initial bool
	// Set only if an upstream is configured and its remote-tracking ref exists.
	hasUpstream bool
	ahead       int
}

// gitFilesToBackup lists the files of a repository that exist only locally:
// untracked, modified and staged files, and the files changed by unpushed commits.
func gitFilesToBackup(projectDirPath, remoteName string) (gitFiles, error) {
	result := gitFiles{}
	includedFiles := make(StringSet)

	// A single status call covers untracked, modified and staged files, plus the upstream state.
	statusStdout, err := runGit(projectDirPath,
		"status", "--porcelain=v2", "--branch", "-z",
		"--untracked-files=all", "--ignore-submodules=all", "--no-renames",
	)
	if err != nil {
		return result, err
	}

	branch := parseGitStatus(includedFiles, statusStdout)

	switch {
	case branch.initial:
		// No commits, so nothing can be unpushed.

	case branch.hasUpstream:
		if branch.ahead > 0 {
			// Files changed since the merge base of HEAD and its upstream.
			stdout, err := runGit(projectDirPath, "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "@{upstream}...HEAD")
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

		stdout, err := runGit(projectDirPath, "log", "--format=", "--name-only", "-z", "--no-renames", "HEAD", "--not", "--remotes="+remoteName)
		if err != nil {
			return result, err
		}
		addGitOutputFiles(includedFiles, stdout)
	}

	result.files = sortedSetValues(includedFiles)

	return result, nil
}

// parseGitStatus adds the existing changed files from `git status --porcelain=v2 --branch -z`
// output to files, and returns the branch information.
// See https://git-scm.com/docs/git-status#_porcelain_format_version_2
func parseGitStatus(files StringSet, stdout []byte) branchStatus {
	branch := branchStatus{}
	hasUpstreamName := false
	hasAheadBehind := false

	add := func(path string) {
		// Untracked nested repositories are reported as directories.
		if path == "" || strings.HasSuffix(path, "/") {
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
	// Avoid taking optional locks (e.g. index refresh) that could conflict with the user's git commands.
	commandArgs := append([]string{"--no-pager", "--no-optional-locks"}, args...)
	cmd := exec.Command("git", commandArgs...)
	cmd.Dir = dir

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return stdout, nil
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

// isUpToDate reports whether the backup file has the same content as the source file.
// Files with the same size and modification time are assumed to be identical, like rsync does.
// Otherwise, the contents are compared and, if refreshTime is set, a matching backup gets the
// source's modification time so that the next run can skip reading it.
func isUpToDate(srcPath string, srcInfo fs.FileInfo, dstPath string, dstInfo fs.FileInfo, refreshTime bool) bool {
	if !dstInfo.Mode().IsRegular() || srcInfo.Size() != dstInfo.Size() {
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
// the backup can be updated or removed later) and the modification time are preserved.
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

	tempFile, err := os.CreateTemp(dstDir, "."+filepath.Base(dstPath)+".*.tmp")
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

	if err = tempFile.Close(); err != nil {
		return err
	}

	if err = os.Chmod(tempPath, srcInfo.Mode().Perm()|0200); err != nil {
		return err
	}

	if err = os.Chtimes(tempPath, srcInfo.ModTime(), srcInfo.ModTime()); err != nil {
		return err
	}

	if err = os.Rename(tempPath, dstPath); err != nil {
		// Windows can't replace a read-only file.
		if chmodErr := os.Chmod(dstPath, 0666); chmodErr == nil {
			err = os.Rename(tempPath, dstPath)
		}
	}

	return err
}

// removeFile removes a file, clearing its read-only flag if necessary (needed on Windows).
func removeFile(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if chmodErr := os.Chmod(path, 0666); chmodErr != nil {
		return err
	}

	return os.Remove(path)
}

// removeEmptyDir removes a directory if it's empty, and ignores it otherwise.
func removeEmptyDir(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) || isDirNotEmpty(err) {
		return nil
	}

	if isAccessDenied(err) {
		if chmodErr := os.Chmod(path, 0755); chmodErr == nil {
			err = os.Remove(path)
			if err == nil || isDirNotEmpty(err) {
				return nil
			}
		}
	}

	return err
}

//#endregion File operations
