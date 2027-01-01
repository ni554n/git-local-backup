# Changelog

## v1.5 - 2027-01-01

This release finds files that earlier versions missed, is much faster, and is a lot more careful about what it deletes. Version 1.2 was never released; its changes are included here.

### Before you upgrade

- Git 2.18 or newer is now required.
- Removed backups now go to the system trash instead of being deleted permanently. Use `--no-trash` for the old behavior.
- The exit code is now non-zero if anything couldn't be backed up, so a scheduled task may start to report failures that used to go unnoticed.
- The backup and projects directories can no longer be inside each other.
- Unexpected arguments are now rejected, so paths with spaces must be quoted.
- If you use the Windows task or the launchd config from the README, compare yours with the updated version.

### Added

- Removed backups are moved to the Recycle Bin or system trash, unless the project still has an identical copy. If the disk has no trash, they are kept with a warning.
- `--no-trash` flag to delete the removed backups permanently.
- The backup directory is created if it doesn't exist, as long as its parent does.
- Warnings about committed files that can't be backed up because there is no remote, and about nested repositories.

### Fixed

Files that were missed:

- Changed files on a detached HEAD, or on a branch that isn't on the remote yet
- Files with non-ASCII characters in their names
- Files with very long paths on Windows

Backups that could be lost or damaged:

- The backup is left untouched if no Git project is found, for example because of a wrong path or a disconnected disk.
- The existing backup of a project is kept if the project can't be read.
- An unquoted path with spaces no longer drops the flags after it, including `--dry-run`.
- An interrupted copy no longer leaves a truncated backup.
- Two runs can no longer work on the same backup directory at the same time.
- A project with a broken `.git` no longer falls back to a repository in a parent directory.

Reliability:

- One failing project no longer stops the backup of the others.
- Read-only backups can be updated and removed on Windows, and files that are briefly locked by another program are retried.
- A path can change from a file to a directory, and the other way around.
- Stuck Git commands time out after 10 minutes.

### Changed

- Projects are scanned in parallel with fewer Git commands.
- Files are compared by size and modification time first. Their contents are only read if the times differ.

## v1.1 - 2025-03-04

### Fixed

- Empty folders were not properly cleaned up on Windows.

## v1.0 - 2024-09-18

Initial release 🎉

[Changes since v1.1](https://github.com/ni554n/git-local-backup/compare/v1.1...v1.5) · [All releases](https://github.com/ni554n/git-local-backup/releases)
