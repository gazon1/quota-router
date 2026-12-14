package deploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

// The rendered deployment is the deployment.
//
// The tool that runs the deployment is the tool that decides what it is:
// docker compose merges the files and the overlays, resolves the variables
// of the environment and refuses a file it cannot parse. The assertions of
// the overlay are made against that rendered document, so an overlay that
// Compose itself would reject fails the build and not the terminal of the
// operator.
func renderedCompose(t *testing.T, files ...string) map[string]any {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed: the rendered deployment cannot be checked")
	}
	// Compose reads the environment of the deployment from the .env file next
	// to the compose files. That file holds the secrets of the deployment and
	// is never committed, so the example stands in for it when it is not
	// there.
	if _, err := os.Stat(".env"); errors.Is(err, fs.ErrNotExist) {
		require.NoError(t, copyFile(".env.example", ".env"))
		t.Cleanup(func() { _ = os.Remove(".env") })
	}
	args := []string{"compose"}
	for _, file := range files {
		args = append(args, "-f", file)
	}
	args = append(args, "config", "--format", "json")
	var stdout, stderr bytes.Buffer
	command := exec.Command("docker", args...)
	command.Stdout = &stdout
	command.Stderr = &stderr
	require.NoError(t, command.Run(), "docker compose %v failed:\n%s", args, stderr.String())
	var document map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &document), "the rendered deployment is not JSON")
	return document
}

// copyFile copies a file of the deployment directory.
func copyFile(from, to string) error {
	content, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, content, 0o600)
}

// serviceOf returns one service of the rendered deployment.
func serviceOf(t *testing.T, document map[string]any, name string) map[string]any {
	t.Helper()
	services, ok := document["services"].(map[string]any)
	require.True(t, ok, "the rendered deployment has no services")
	service, ok := services[name].(map[string]any)
	require.True(t, ok, "the rendered deployment has no %s service", name)
	return service
}

// listOf returns a list of the rendered document.
func listOf(value any) []any {
	list, _ := value.([]any)
	return list
}

// mapOf returns a mapping of the rendered document.
func mapOf(value any) map[string]any {
	mapping, _ := value.(map[string]any)
	return mapping
}
