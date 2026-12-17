package deploymentbackup

import "fmt"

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
func noSafePublication(outDir, reason string) error {
	return fmt.Errorf("the restore cannot be published as %s: %s", outDir, reason)
}
