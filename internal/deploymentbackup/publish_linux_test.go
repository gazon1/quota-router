//go:build linux

package deploymentbackup

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	err := publicationRefusal(out, errors.New("operation not supported"))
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
	assert.Contains(t, message, "btrfs (kernel 4.9 and later)",
		"the refusal does not name the filesystems that support the publication")
	assert.Contains(t, message, "QUOTA_ROUTER_RESTORE_DIR",
		"the refusal does not name the way out")
}
