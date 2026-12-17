//go:build !linux

package deploymentbackup

// publishDir publishes the staged directory of a restore under the name of
// the destination, and it replaces nothing.
//
// The platform does not know the atomic publication that replaces nothing,
// and a plain rename would replace a file that another process put there in
// the meantime. The publication is refused rather than emulated with a
// sequence of steps that only looks atomic.
func publishDir(tmp, outDir string) error {
	return noSafePublication(outDir,
		"the platform has no atomic publication that replaces nothing, and a plain rename would replace the content of another process",
		"the filesystems that support the publication are "+supportedFilesystems,
		"the way out: the publication is a Linux operation: run the restore on the host of the deployment, where the publication is atomic")
}
