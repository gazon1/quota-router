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
// silently, and every one of them is made against the rendered deployment:
// the file of the overlay is an input, the merged document is the
// deployment.
func TestBifrostOverlayContract(t *testing.T) {
	document := renderedCompose(t, "compose.yaml", "compose.bifrost.override.yaml")
	gateway := serviceOf(t, document, "bifrost")

	// The image is pinned by a full digest: a truncated digest is an invalid
	// reference that would only fail at run time.
	image, _ := gateway["image"].(string)
	assert.Regexp(t,
		regexp.MustCompile(`^ghcr\.io/[a-z0-9-]+/quota-router-bifrost:(v2\.9\.0-embedded|sha-[0-9a-f]{40})@sha256:[0-9a-f]{64}$`),
		image,
		"the gateway is not pinned by a full tag@sha256:<64 hex> digest")

	// The pinned digest is the one the publication workflow recorded, so the
	// overlay and the record cannot drift apart.
	assert.Equal(t, readPinnedImage(t), image,
		"the image of the gateway is not the digest recorded in deploy/bifrost-image.env")

	// The gateway asks the Controller for a decision before every dispatch,
	// so it starts after the Controller is healthy.
	depends := mapOf(gateway["depends_on"])
	controller := mapOf(depends["quota-controller"])
	assert.Equal(t, "service_healthy", controller["condition"],
		"the gateway does not wait for a healthy controller")

	// The inference endpoint is authenticated and reachable from the
	// loopback only: a published port on every interface would expose the
	// gateway to the network.
	ports := listOf(gateway["ports"])
	require.Len(t, ports, 1, "the gateway must publish exactly one host port")
	port := mapOf(ports[0])
	assert.Equal(t, "127.0.0.1", port["host_ip"], "the gateway is published on every interface")
	assert.Equal(t, "8081", port["published"], "the gateway is published on an unexpected port")
	assert.Equal(t, float64(8080), port["target"], "the gateway is published on an unexpected container port")

	// The inference endpoint is authenticated, so a process on the host still
	// needs the virtual key.
	environment := mapOf(gateway["environment"])
	_, ok := environment["BIFROST_VIRTUAL_KEY"]
	assert.True(t, ok, "the gateway has no virtual key, so the inference endpoint is unauthenticated")

	// The state of the spool of the usage events is one aggregated field: a
	// backlog, a dead letter and an error of the file system of the spool
	// all make the gateway unhealthy, and a check of a single counter would
	// miss the two of them. The marker of a failed write of the state and
	// the freshness of the file are what keep a gateway that lost its
	// accounting from being called healthy.
	health := mapOf(gateway["healthcheck"])
	test := listOf(health["test"])
	require.Len(t, test, 2, "the health check of the gateway is not a shell command")
	command, _ := test[1].(string)
	assert.Contains(t, command, "usage-outbox/status.json",
		"the health check does not read the state of the usage outbox")
	assert.Contains(t, command, `"healthy":true`,
		"the health check does not read the aggregated state of the usage outbox")
	assert.Contains(t, command, "status.json.failed",
		"the health check ignores a failed write of the state of the spool")
	assert.Contains(t, command, "-mmin -2",
		"the health check does not check the freshness of the state of the spool")
	assert.NotContains(t, command, `pending":0`,
		"the health check reads one counter instead of the aggregated state")

	// The root filesystem of the gateway is read-only, but its SQLite store
	// needs a temporary file for a schema change. Without a writable and
	// bounded /tmp the gateway does not start at all: it restarts in a loop
	// and the deployment is broken while the overlay looks fine.
	assert.Equal(t, true, gateway["read_only"], "the root filesystem of the gateway is writable")
	tmpfs := listOf(gateway["tmpfs"])
	require.Len(t, tmpfs, 1, "the gateway has no writable /tmp")
	temporary, _ := tmpfs[0].(string)
	assert.Contains(t, temporary, "/tmp", "the writable temporary file system of the gateway is not /tmp")
	assert.Regexp(t, regexp.MustCompile(`size=\d+[kmg]`), temporary,
		"the temporary file system of the gateway is not bounded")

	// A stream in flight is drained before the container is stopped.
	grace, _ := gateway["stop_grace_period"].(string)
	assert.NotEmpty(t, grace, "the gateway has no grace period for the streams in flight")
}

// The floating tag of an image is a rule of the text of the files and not of
// the rendered document: a tag that no service of the deployment uses is not
// rendered, and it is still a floating tag.
func TestTheDeploymentHasNoFloatingImageTag(t *testing.T) {
	for _, file := range []string{"compose.yaml", "compose.bifrost.override.yaml"} {
		raw, err := os.ReadFile(file)
		require.NoError(t, err, "read %s", file)
		doc := stripComments(string(raw))
		assert.NotContains(t, doc, ":latest", "%s: floating image tag (:latest)", file)
		assert.NotContains(t, doc, ":stable", "%s: floating image tag (:stable)", file)
	}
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
