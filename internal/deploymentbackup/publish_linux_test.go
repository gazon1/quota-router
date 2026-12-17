//go:build linux

package deploymentbackup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// A refused publication has to say what happened and what to do about it:
// the filesystem of the destination, the kernel of the host, the filesystems
// that do support the publication and the way of asking for one of them
// (issue #264).
//
// The refusal itself cannot be staged from the outside on a filesystem that
// supports the publication, so the message it carries is proved here.
func TestARefusedPublicationNamesTheFilesystemTheKernelAndTheWayOut(t *testing.T) {
	out := filepath.Join(t.TempDir(), "staged")
	err := publicationRefusal(out, errors.New("operation not supported"),
		"the filesystem does not support a publication that replaces nothing")
	require.Error(t, err, "a filesystem without the publication is refused")

	message := err.Error()
	assert.Contains(t, message, out, "the refusal does not name the destination")
	assert.Contains(t, message, "operation not supported",
		"the refusal does not keep the reason of the kernel")
	assert.Contains(t, message, "is on a ",
		"the refusal does not name the filesystem of the destination")
	assert.Contains(t, message, "the kernel of the host is", "the refusal does not name the kernel")
	assert.Contains(t, message, "ext4 (kernel 3.15 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "btrfs (kernel 3.17 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "xfs (kernel 4.0 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "tmpfs (kernel 3.17 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "QUOTA_ROUTER_RESTORE_DIR",
		"the refusal does not name the way out")
}

// Every refusal of the kernel is refused, and none of them is a plain
// rename: a plain rename replaces the content of another process, and the
// destination of the publication belongs to somebody else as soon as it is
// taken.
//
// The refusals of the kernel that are not the ones of a filesystem that does
// not know the flag are told apart: a kernel that does not know the syscall
// at all is not a filesystem to be looked for (issue #264).
func TestEveryRefusalOfTheKernelIsRefusedWithoutAReplace(t *testing.T) {
	out := filepath.Join(t.TempDir(), "staged")
	require.NoError(t, os.MkdirAll(out, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(out, "the-file-of-another-process"), []byte("not ours"), 0o600))

	cases := []struct {
		name   string
		cause  error
		reason string
	}{
		{name: "the name is taken", cause: unix.EEXIST, reason: "already exists"},
		{name: "the kernel does not know the syscall", cause: unix.ENOSYS, reason: "the kernel of the host does not know"},
		{name: "the filesystem does not know the flag", cause: unix.EINVAL, reason: "the filesystem does not support"},
		{name: "the filesystem does not know the operation", cause: unix.EOPNOTSUPP, reason: "the filesystem does not support"},
		{name: "the filesystem does not know the operation either", cause: unix.ENOTSUP, reason: "the filesystem does not support"},
		{name: "the kernel refuses for a reason of its own", cause: unix.EPERM, reason: "publish the restored directory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := publicationError(out, tc.cause)
			require.Error(t, err, "the refusal of the kernel is not refused")
			assert.Contains(t, err.Error(), tc.reason, "the refusal does not name the reason")

			// The destination of another process is left alone: a refusal
			// is not a publication that replaces something.
			raw, readErr := os.ReadFile(filepath.Join(out, "the-file-of-another-process"))
			require.NoError(t, readErr, "the refusal deleted the content of another process")
			assert.Equal(t, "not ours", string(raw))
		})
	}
}

// A refusal of a kernel that does not know the syscall is not the refusal of
// a filesystem: no filesystem of the host can publish the restore, and a way
// out that names one sends the operator after a filesystem that is not the
// cause (issue #264).
func TestARefusalOfAKernelThatDoesNotKnowTheSyscallDoesNotSendTheOperatorAfterAFilesystem(t *testing.T) {
	out := filepath.Join(t.TempDir(), "staged")
	err := publicationError(out, unix.ENOSYS)
	require.Error(t, err, "a kernel that does not know the syscall is not refused")

	message := err.Error()
	assert.Contains(t, message, "the kernel of the host does not know",
		"the refusal does not name the cause")
	assert.Contains(t, message, "is on a ",
		"the refusal does not name the filesystem of the destination")
	assert.Contains(t, message, "the kernel of the host is",
		"the refusal does not name the kernel")
	assert.Contains(t, message, "ext4 (kernel 3.15 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "QUOTA_ROUTER_RESTORE_DIR",
		"the refusal does not name the directory of the staged restore")
	assert.NotContains(t, message,
		"point QUOTA_ROUTER_RESTORE_DIR at a directory of a filesystem that supports",
		"the refusal tells the operator that another filesystem would help, and none would")
}

// The refusal of a kernel that refused for a reason of its own keeps the
// diagnostics of every refusal: the operator knows where it happened and
// what the host is. The filesystem of the destination is not the cause that
// is known here, and the refusal does not blame it.
func TestARefusalOfTheKernelThatIsNotTheFilesystemKeepsItsDiagnostics(t *testing.T) {
	out := filepath.Join(t.TempDir(), "staged")
	err := publicationError(out, unix.EPERM)
	require.Error(t, err, "the refusal of the kernel is not refused")

	message := err.Error()
	assert.Contains(t, message, "publish the restored directory",
		"the refusal does not name the operation that failed")
	assert.Contains(t, message, "operation not permitted",
		"the refusal does not keep the reason of the kernel")
	assert.Contains(t, message, "is on a ",
		"the refusal does not name the filesystem of the destination")
	assert.Contains(t, message, "the kernel of the host is",
		"the refusal does not name the kernel")
	assert.Contains(t, message, "tmpfs (kernel 3.17 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "QUOTA_ROUTER_RESTORE_DIR",
		"the refusal does not name the directory of the staged restore")
}

// A destination whose filesystem cannot be read is told so: the refusal
// names the reason instead of naming a filesystem that is not known, and it
// keeps the other diagnostics of a refusal.
func TestARefusalThatCannotNameTheFilesystemOfTheDestinationSaysSo(t *testing.T) {
	out := filepath.Join(t.TempDir(), "no-such-directory", "staged")
	err := publicationError(out, unix.EOPNOTSUPP)
	require.Error(t, err, "a filesystem that cannot be read is not refused")

	message := err.Error()
	assert.Contains(t, message, "could not be read",
		"the refusal does not say that the filesystem of the destination could not be read")
	assert.Contains(t, message, "the kernel of the host is",
		"the refusal does not name the kernel")
	assert.Contains(t, message, "ext4 (kernel 3.15 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "QUOTA_ROUTER_RESTORE_DIR",
		"the refusal does not name the way out")
}
