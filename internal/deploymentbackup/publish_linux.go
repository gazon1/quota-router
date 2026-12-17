//go:build linux

package deploymentbackup

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// publishDir publishes the staged directory of a restore under the name of
// the destination, and it replaces nothing.
//
// The name is taken with renameat2(RENAME_NOREPLACE): the kernel refuses
// the publication when the name is taken, so a restore that lost the race
// against another process leaves the directory of the other process alone.
// A plain rename would replace a file that another process put there in the
// meantime, and a restore would destroy what is not its own.
func publishDir(tmp, outDir string) error {
	err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, outDir, unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EEXIST):
		return destinationTaken(outDir)
	case errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EINVAL),
		errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
		// The filesystem does not know the flag. A plain rename would replace
		// a file that another process put there in the meantime, and a
		// restore would destroy what is not its own: the publication is
		// refused instead of being emulated with steps that are not atomic.
		// The refusal keeps the reason of the kernel: an operator who is
		// told that the filesystem does not support the publication cannot
		// tell a filesystem that does not know the flag from a kernel that
		// does not know it either.
		return publicationRefusal(outDir, err)
	default:
		return fmt.Errorf("publish the restored directory %s: %w", outDir, err)
	}
}

// publicationRefusal is the refusal of a publication that the filesystem of
// the destination cannot do atomically.
//
// It names the cause, the refusal of the kernel, the filesystem, the kernel,
// the filesystems that do support the publication and the way of asking for
// one of them: a refusal that only explains the principle leaves the
// operator without a next step.
func publicationRefusal(outDir string, cause error) error {
	return noSafePublication(outDir,
		"the filesystem does not support a publication that replaces nothing, and a plain rename would replace the content of another process",
		fmt.Sprintf("the kernel refused the publication: %v", cause),
		filesystemOf(outDir),
		kernelOf(),
		"the filesystems that support the publication are "+supportedFilesystems,
		restoreDirWayOut)
}

// filesystemOf names the filesystem of the destination, so that a refusal
// says where it happens and not only that it happens.
//
// The destination does not exist yet: it is the name the restore is
// published under. The filesystem of the directory that holds it is the one
// that would carry the publication.
func filesystemOf(outDir string) string {
	dir := filepath.Dir(outDir)
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return fmt.Sprintf("the filesystem of the destination %s could not be read: %v", dir, err)
	}
	return fmt.Sprintf("the destination %s is on a %s filesystem", dir, filesystemName(stat.Type))
}

// filesystemName names the type of a filesystem by its magic number. A
// filesystem this build does not know is named by its number, because the
// name of a filesystem nobody knows is not a diagnosis.
func filesystemName(magic int64) string {
	switch magic {
	case unix.EXT4_SUPER_MAGIC:
		return "ext4"
	case unix.BTRFS_SUPER_MAGIC:
		return "btrfs"
	case unix.XFS_SUPER_MAGIC:
		return "xfs"
	case unix.TMPFS_MAGIC:
		return "tmpfs"
	case unix.OVERLAYFS_SUPER_MAGIC:
		return "overlayfs"
	case unix.FUSE_SUPER_MAGIC:
		return "fuse"
	default:
		return fmt.Sprintf("filesystem of the type 0x%x", magic)
	}
}

// kernelOf names the kernel of the host, because the support of the
// publication is a fact of the kernel as well as of the filesystem.
func kernelOf() string {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return fmt.Sprintf("the kernel of the host could not be read: %v", err)
	}
	return fmt.Sprintf("the kernel of the host is %s", unix.ByteSliceToString(uts.Release[:]))
}
