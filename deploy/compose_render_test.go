package deploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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
	document, _ := renderCompose(t, files...)
	return document
}

// renderCompose renders the deployment and reports the directory the
// render was made in. The directory is the one the render reads the files
// of the deployment from and the one it reads the environment from, and a
// test that says that the working tree is not that directory says that the
// render cannot write into the working tree.
func renderCompose(t *testing.T, files ...string) (map[string]any, string) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed: the rendered deployment cannot be checked")
	}
	project := projectDirectoryOfTheRender(t)
	args := []string{"compose", "--env-file", filepath.Join(project, ".env")}
	for _, file := range files {
		args = append(args, "-f", filepath.Join(project, file))
	}
	args = append(args, "config", "--format", "json")
	var stdout, stderr bytes.Buffer
	command := exec.Command("docker", args...)
	command.Stdout = &stdout
	command.Stderr = &stderr
	require.NoError(t, command.Run(), "docker compose %v failed:\n%s", args, stderr.String())
	var document map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &document), "the rendered deployment is not JSON")
	return document, project
}

// projectDirectoryOfTheRender builds the directory the render is made in.
//
// Compose reads the environment of the deployment from the .env file next
// to the compose files, and the service of the proxy names that file
// itself. The file holds the secrets of the deployment and is never
// committed, so the example stands in for it when it is not there.
//
// The render does not need that file in the working tree: a test that writes
// .env into the working tree overwrites the environment of the operator,
// takes it away from the next run and leaves a file behind that the next run
// does not expect. Two runs at the same time fight over the same file as
// well.
//
// The directory of the render holds a copy of the environment and a link to
// every file of the working tree, so the deployment is rendered from the
// same files and with the same variables, and the working tree keeps the
// environment it had.
func projectDirectoryOfTheRender(t *testing.T) string {
	t.Helper()
	working, err := filepath.Abs(".")
	require.NoError(t, err, "the directory of the deployment")
	project := t.TempDir()
	entries, err := os.ReadDir(working)
	require.NoError(t, err, "read the directory of the deployment")
	for _, entry := range entries {
		if entry.Name() == ".env" {
			// The environment of the operator is copied into the directory of
			// the render, and the file of the working tree is left alone.
			continue
		}
		link := filepath.Join(project, entry.Name())
		require.NoError(t, os.Symlink(filepath.Join(working, entry.Name()), link),
			"link %s into the directory of the render", entry.Name())
	}
	source := ".env.example"
	if _, err := os.Stat(".env"); err == nil {
		source = ".env"
	}
	require.NoError(t, copyFile(source, filepath.Join(project, ".env")))
	return project
}

// copyFile copies a file of the deployment directory.
func copyFile(from, to string) error {
	content, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, content, 0o600)
}

// The rendered deployment does not touch the environment of the working
// tree.
//
// The environment of the deployment is the file .env of the working tree,
// and it holds the secrets of the deployment. A test that writes into the
// working tree overwrites the environment of the operator, takes it away
// from the next run and leaves a file behind that the next run does not
// expect. The render reads a copy of the environment in a temporary
// directory and the working tree keeps the file it had.
func TestTheRenderedDeploymentDoesNotTouchTheEnvironmentOfTheWorkingTree(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed: the rendered deployment cannot be checked")
	}
	before, existed := readEnvOfTheWorkingTree(t)
	_, project := renderCompose(t, "compose.yaml")
	after, exists := readEnvOfTheWorkingTree(t)
	require.Equal(t, existed, exists, "the rendered deployment changed the .env file of the working tree")
	require.Equal(t, before, after, "the rendered deployment changed the .env file of the working tree")

	// The render is made in a temporary directory and not in the working
	// tree. The service of the proxy names the environment of the deployment
	// by its path, and Compose wants that file to be there, so a render that
	// runs in the working tree has to put it there: a file of the operator is
	// overwritten, a file another process wrote is removed, and two runs at
	// the same time fight over the same file. The render of a temporary
	// directory cannot write into the working tree at all.
	working, err := filepath.Abs(".")
	require.NoError(t, err, "the directory of the deployment")
	require.NotEqual(t, working, project,
		"the render is made in the working tree and can write into it")
	// The environment of the render is a copy and not a link: a link would
	// be the file of the operator, and the render would write into it.
	info, err := os.Lstat(filepath.Join(project, ".env"))
	require.NoError(t, err, "the environment of the render")
	require.Zero(t, info.Mode()&os.ModeSymlink,
		"the environment of the render is a link to the environment of the operator")
}

// readEnvOfTheWorkingTree reads the environment of the working tree and
// says whether it is there.
func readEnvOfTheWorkingTree(t *testing.T) (string, bool) {
	t.Helper()
	raw, err := os.ReadFile(".env")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		t.Fatalf("read the environment of the working tree: %v", err)
	}
	return string(raw), true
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
