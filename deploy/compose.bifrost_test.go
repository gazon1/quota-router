package deploy

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The overlay of the Bifrost gateway pins the published artifact, keeps the
// gateway off the network and makes it depend on a Controller that answers.
// Each assertion encodes a rule of issue #182 that would otherwise regress
// silently.
func TestBifrostOverlayContract(t *testing.T) {
	raw, err := os.ReadFile("compose.bifrost.override.yaml")
	require.NoError(t, err, "read compose.bifrost.override.yaml")
	doc := string(raw)
	services, ok := serviceBlocks(stripComments(doc))
	require.True(t, ok, "compose.bifrost.override.yaml: no top-level services: mapping")
	require.Contains(t, services, "bifrost", "compose.bifrost.override.yaml: the bifrost service is missing")
	block := services["bifrost"]

	// The image is pinned by a full digest: a truncated digest is an invalid
	// reference that would only fail at run time.
	// The tag is either the release tag or the sha tag of the commit that
	// published it. Both name the same bytes, and the digest is what the
	// deployment runs.
	digest := regexp.MustCompile(`ghcr\.io/[a-z0-9-]+/quota-router-bifrost:(v2\.9\.0-embedded|sha-[0-9a-f]{40})@sha256:[0-9a-f]{64}\b`)
	assert.True(t, digest.MatchString(block),
		"compose.bifrost.override.yaml: the bifrost image is not pinned by a full tag@sha256:<64 hex> digest")
	assert.NotContains(t, stripComments(doc), ":latest", "compose.bifrost.override.yaml: floating image tag")
	assert.NotContains(t, stripComments(doc), ":stable", "compose.bifrost.override.yaml: floating image tag")

	// The pinned digest is the one the publication workflow recorded, so the
	// overlay and the record cannot drift apart.
	pinned := readPinnedImage(t)
	assert.Contains(t, block, pinned,
		"compose.bifrost.override.yaml: the image is not the digest recorded in deploy/bifrost-image.env")

	// The gateway asks the Controller for a decision before every dispatch,
	// so it starts after the Controller is healthy.
	assert.Contains(t, block, "quota-controller", "compose.bifrost.override.yaml: the gateway does not depend on the controller")
	assert.Contains(t, block, "condition: service_healthy",
		"compose.bifrost.override.yaml: the gateway does not wait for a healthy controller")

	// The inference endpoint is authenticated and reachable from the
	// loopback only: a published port on every interface would expose the
	// gateway to the network.
	ports := publishedPorts(block)
	require.Len(t, ports, 1, "compose.bifrost.override.yaml: the gateway must publish exactly one host port")
	assert.Equal(t, "127.0.0.1:8081:8080", ports[0],
		"compose.bifrost.override.yaml: the gateway must publish 127.0.0.1:8081:8080")
	assert.Contains(t, block, "BIFROST_VIRTUAL_KEY",
		"compose.bifrost.override.yaml: the gateway has no virtual key, so the inference endpoint is unauthenticated")

	// The state of the spool of the usage events is one aggregated field: a
	// backlog, a dead letter and an error of the file system of the spool
	// all make the gateway unhealthy, and a check of a single counter would
	// miss the two of them.
	assert.Contains(t, block, "usage-outbox/status.json",
		"compose.bifrost.override.yaml: the health check does not read the backlog of the usage events")
	assert.Contains(t, block, `"healthy":true`,
		"compose.bifrost.override.yaml: the health check does not read the aggregated state of the usage outbox")
	assert.NotContains(t, block, `pending\":0`,
		"compose.bifrost.override.yaml: the health check reads one counter instead of the aggregated state")
	// A state file that could not be refreshed is the state of an earlier
	// moment: the marker of a failed write and the freshness of the file
	// are what keep a gateway that lost its accounting from being called
	// healthy.
	assert.Contains(t, block, "status.json.failed",
		"compose.bifrost.override.yaml: the health check ignores a failed write of the state of the spool")
	assert.Contains(t, block, "-mmin -2",
		"compose.bifrost.override.yaml: the health check does not check the freshness of the state of the spool")

	// A stream in flight is drained before the container is stopped.
	assert.Contains(t, block, "stop_grace_period:",
		"compose.bifrost.override.yaml: the gateway has no grace period for the streams in flight")

	// The root filesystem of the gateway is read-only, but its SQLite store
	// needs a temporary file for a schema change. Without a writable /tmp the
	// gateway does not start at all: it restarts in a loop and the deployment
	// is broken while the overlay looks fine.
	assert.Contains(t, block, "tmpfs:",
		"compose.bifrost.override.yaml: the read-only gateway has no writable /tmp, so it cannot start")
}

// readPinnedImage returns the image reference the publication workflow
// recorded.
func readPinnedImage(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("bifrost-image.env")
	require.NoError(t, err, "read bifrost-image.env")
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "BIFROST_IMAGE=") {
			return strings.TrimSpace(strings.TrimPrefix(line, "BIFROST_IMAGE="))
		}
	}
	t.Fatal("bifrost-image.env: no BIFROST_IMAGE")
	return ""
}
