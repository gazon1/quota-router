//go:build linux

package deploymentbackup

import (
	"errors"
	"fmt"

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
		return noSafePublication(outDir,
			"the filesystem does not support a publication that replaces nothing, and a plain rename would replace the content of another process")
	default:
		return fmt.Errorf("publish the restored directory %s: %w", outDir, err)
	}
}
