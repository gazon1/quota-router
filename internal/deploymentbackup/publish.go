package deploymentbackup

import (
	"fmt"
	"strings"
)

// The filesystems that support the atomic publication that replaces
// nothing, with the kernel that introduced the support. The list is the way
// out of a refusal: the operator points the directory of the staged restore
// at one of them.
const supportedFilesystems = "ext4 (kernel 3.15 and later), btrfs (kernel 4.9 and later), xfs (kernel 4.0 and later) and tmpfs (kernel 4.9 and later)"

// The way out of a refused publication on Linux: the staged restore is
// written through the bind mount of $stage, and the directory of the stage is
// chosen by QUOTA_ROUTER_RESTORE_DIR.
const restoreDirWayOut = "the way out: the staged restore is written through the bind mount of $stage, whose directory is chosen by QUOTA_ROUTER_RESTORE_DIR: point QUOTA_ROUTER_RESTORE_DIR at a directory of a filesystem that supports the publication and run the restore again"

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
