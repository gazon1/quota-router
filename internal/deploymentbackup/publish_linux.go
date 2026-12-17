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
	if err == nil {
		return nil
	}
	return publicationError(outDir, err)
}

// publicationError is the error of a publication that the kernel refused.
//
// The refusal of the kernel is read as it is: the name is taken by somebody
// else, the filesystem or the kernel does not know the publication that
// replaces nothing, or the kernel refused for a reason of its own. There is
// no fallback to a plain rename in any of them: a plain rename would replace
// a file that another process put there in the meantime, and a restore would
// destroy what is not its own.
func publicationError(outDir string, cause error) error {
	switch {
	case errors.Is(cause, unix.EEXIST):
		return destinationTaken(outDir)
	case errors.Is(cause, unix.ENOSYS):
		// The kernel does not know the syscall at all: no filesystem of the
		// host can do the publication, and another filesystem would not help
		// either. The refusal says so, and its way out does not send the
		// operator after a filesystem that is not the cause: the way out of a
		// kernel that does not know the syscall is another host.
		return publicationRefusalWithWayOut(outDir, cause,
			"the kernel of the host does not know a publication that replaces nothing",
			missingSyscallWayOut)
	case errors.Is(cause, unix.EINVAL), errors.Is(cause, unix.EOPNOTSUPP),
		errors.Is(cause, unix.ENOTSUP):
		// The filesystem does not know the flag. A plain rename would replace
		// a file that another process put there in the meantime, and a
		// restore would destroy what is not its own: the publication is
		// refused instead of being emulated with steps that are not atomic.
		// The refusal keeps the reason of the kernel: an operator who is
		// told that the filesystem does not support the publication sees the
		// refusal of the kernel beside it.
		return publicationRefusal(outDir, cause,
			"the filesystem does not support a publication that replaces nothing, and a plain rename would replace the content of another process")
	default:
		// The kernel refused for a reason of its own. The refusal keeps the
		// diagnostics of every other refusal: the filesystem of the
		// destination, the kernel of the host, the filesystems that do
		// support the publication and the way of asking for one of them. The
		// reason is not the one of a filesystem that does not know the flag,
		// and the refusal does not blame a filesystem that may be innocent.
		return publicationRefusalWithWayOut(outDir, cause,
			fmt.Sprintf("the kernel refused the publication for a reason of its own: publish the restored directory %s again once the reason of the refusal is gone", outDir),
			unknownReasonWayOut)
	}
}

// publicationRefusal is the refusal of a publication that the filesystem of
// the destination cannot do atomically.
//
// It names the cause, the refusal of the kernel, the filesystem, the kernel,
// the filesystems that do support the publication and the way of asking for
// one of them: a refusal that only explains the principle leaves the
// operator without a next step. The cause is said in the words of the case
// that refused: the filesystem does not know the flag, or the kernel does
// not know the syscall at all.
func publicationRefusal(outDir string, cause error, reason string) error {
	return publicationRefusalWithWayOut(outDir, cause, reason, restoreDirWayOut)
}

// publicationRefusalWithWayOut is the refusal of a publication that cannot
// be done atomically, with the way out that belongs to the cause of it.
//
// The way out is a field of the refusal and not a constant: the cause
// decides it. A filesystem that does not know the flag is answered with
// another filesystem, and a kernel that does not know the syscall is not:
// a way out that names a filesystem for a refusal of the kernel sends the
// operator after a filesystem that is not the cause.
func publicationRefusalWithWayOut(outDir string, cause error, reason, wayOut string) error {
	return noSafePublication(outDir,
		reason,
		fmt.Sprintf("the kernel refused the publication: %v", cause),
		filesystemOf(outDir),
		kernelOf(),
		"the filesystems that support the publication are "+supportedFilesystems,
		wayOut)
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
	return fmt.Sprintf("the destination %s is on a %s filesystem", dir, filesystemName(int64(stat.Type)))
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
