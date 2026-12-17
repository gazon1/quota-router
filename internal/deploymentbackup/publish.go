package deploymentbackup

import (
	"fmt"
	"strings"
)

// The filesystems that support the atomic publication that replaces
// nothing, with the kernel that introduced the support. The list is the way
// out of a refusal: the operator points the directory of the staged restore
// at one of them.
//
// The versions are the ones the manual of renameat2(2) names: ext4 since
// Linux 3.15, btrfs and tmpfs since Linux 3.17, xfs since Linux 4.0, and
// many other filesystems since Linux 4.9. A version that is not the minimal
// one of its filesystem sends an operator to a kernel that is older than the
// one it already has.
const supportedFilesystems = "ext4 (kernel 3.15 and later), btrfs (kernel 3.17 and later), xfs (kernel 4.0 and later) and tmpfs (kernel 3.17 and later)"

// The way out of a refused publication on Linux: the staged restore is
// written through the bind mount of $stage, and the directory of the stage is
// chosen by QUOTA_ROUTER_RESTORE_DIR.
const restoreDirWayOut = "the way out: the staged restore is written through the bind mount of $stage, whose directory is chosen by QUOTA_ROUTER_RESTORE_DIR: point QUOTA_ROUTER_RESTORE_DIR at a directory of a filesystem that supports the publication and run the restore again"

// missingSyscallWayOut is the way out of a host whose kernel does not know
// the syscall at all.
//
// The refusal of such a host is not the refusal of a filesystem: no
// filesystem of the host can publish the restore, and another one would not
// help either. The way out says so, and it names the directory of the staged
// restore only to say that it does not change the refusal of the kernel: an
// operator that is told that another filesystem would help looks for a
// filesystem that is not the cause.
const missingSyscallWayOut = "the way out: the kernel of the host does not know the syscall at all, so no filesystem of this host can publish the restore: QUOTA_ROUTER_RESTORE_DIR does not help here, because the refusal is the kernel and not the filesystem: run the restore on a host whose kernel knows the publication that replaces nothing (Linux 3.15 and later)"

// unknownReasonWayOut is the way out of a refusal of the kernel whose reason
// is not one that is known here.
//
// The filesystem of the destination is not the cause that is known here, and
// the refusal says so instead of blaming a filesystem that may be innocent.
const unknownReasonWayOut = "the way out: the reason of the refusal of the kernel is not one that is known here, and the filesystem of the destination is not the cause of it: QUOTA_ROUTER_RESTORE_DIR names the directory of the staged restore and does not change the refusal of the kernel: run the restore again once the reason of the refusal is gone"

// destinationTaken is the error of a publication that found the name of the
// destination taken by somebody else.
func destinationTaken(outDir string) error {
	return fmt.Errorf("the directory %s already exists; refusing to write over it", outDir)
}

// noSafePublication is the error of a place where a directory cannot be
// published under a name that replaces nothing.
//
// The publication of a restore has to be atomic and has to replace nothing:
// the content of another process may never be destroyed by a restore. Where
// the platform cannot do that, the restore is refused instead of being
// published with a sequence of steps that only looks atomic.
//
// The refusal names the way out of it: the cause, the filesystems that do
// support the publication and the way of asking for one of them. A refusal
// that only explains the principle leaves the operator without a next step.
func noSafePublication(outDir string, reasons ...string) error {
	return fmt.Errorf("the restore cannot be published as %s: %s", outDir, strings.Join(reasons, "; "))
}
