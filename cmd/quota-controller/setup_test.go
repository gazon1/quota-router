package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gazon1/quota-router/internal/config"
)

// setupPaths returns the paths of one setup run inside a temporary directory.
func setupPaths(t *testing.T) (secrets, out string) {
	t.Helper()
	dir := t.TempDir()
	return filepath.Join(dir, ".env"), filepath.Join(dir, "bifrost-config.json")
}

// canonicalSource is the canonical configuration of the repository.
func canonicalSource(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "deploy", "bifrost-config.source.yaml"))
	if err != nil {
		t.Fatalf("resolve the canonical configuration: %v", err)
	}
	return path
}

// readSecrets reads the variables of the secrets file.
func readSecrets(t *testing.T, path string) map[string]string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the secrets file: %v", err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		out[name] = value
	}
	return out
}

// A clean checkout is initialized with one command: the internal credentials
// are generated, the gateway configuration is written and the run reports the
// provider credentials that are missing by name.
func TestSetupPreparesACleanCheckout(t *testing.T) {
	secrets, out := setupPaths(t)
	var stdout, stderr bytes.Buffer

	code := setup([]string{
		"--secrets", secrets,
		"--source", canonicalSource(t),
		"--out", out,
	}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("setup reported success although the provider credentials are missing:\n%s", stdout.String())
	}
	values := readSecrets(t, secrets)
	for _, name := range internalCredentials {
		if values[name] == "" {
			t.Fatalf("%s was not provisioned", name)
		}
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("the gateway configuration was not written: %v", err)
	}
	for _, name := range []string{
		"QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY",
		"QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY",
		"COMMANDCODE_API_KEY_A",
	} {
		if !strings.Contains(stdout.String(), name) {
			t.Fatalf("the report does not name the missing credential %s:\n%s", name, stdout.String())
		}
	}
}

// The credential of a provider is reported under the name of the variable
// the configuration loader reads: a hyphen inside the id of a provider is
// written with the escape the loader decodes, so the report names the
// variable that really holds the credential.
func TestTheProviderCredentialIsNamedTheWayTheLoaderReadsIt(t *testing.T) {
	cfg := config.Config{Providers: map[string]config.Provider{
		"commandcode": {},
		"foo-bar":     {},
	}}
	required := requiredCredentials(cfg, nil)
	names := map[string]string{}
	for _, credential := range required {
		names[credential.Provider] = credential.Variable
	}
	if names["commandcode"] != "QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY" {
		t.Fatalf("the credential of commandcode is named %q", names["commandcode"])
	}
	if names["foo-bar"] != "QUOTA_ROUTER_PROVIDERS__FOO_H_BAR__API_KEY" {
		t.Fatalf("the credential of foo-bar is named %q", names["foo-bar"])
	}

	// The variable the loader reads is the variable the report asks for: a
	// credential that is set is not reported missing.
	t.Setenv("QUOTA_ROUTER_PROVIDERS__FOO_H_BAR__API_KEY", "provider-secret")
	for _, credential := range missingProviderCredentials(secretsFile{}, required) {
		if credential.Provider == "foo-bar" {
			t.Fatal("the credential of foo-bar was reported missing although the environment holds it")
		}
	}
}

// A provider whose id the environment cannot address is refused before the
// report of the missing credentials: the report would otherwise name a
// variable that can never be set and send the operator after a credential
// that does not exist.
func TestSetupRefusesAProviderIDTheEnvironmentCannotAddress(t *testing.T) {
	for _, id := range []string{"a_h_b", "FooBar", "foo/bar", "foo bar"} {
		dir := t.TempDir()
		source := filepath.Join(dir, "source.yaml")
		body := "providers:\n  " + id + ":\n    base_url: https://api.example.test/v1\n"
		if err := os.WriteFile(source, []byte(body), 0o600); err != nil {
			t.Fatalf("write the canonical source: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := setup([]string{
			"--secrets", filepath.Join(dir, ".env"),
			"--source", source,
			"--out", filepath.Join(dir, "bifrost-config.json"),
		}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("setup accepted the provider id %q:\n%s", id, stdout.String())
		}
		if !strings.Contains(stderr.String(), id) {
			t.Fatalf("the report does not name the provider id %q:\n%s", id, stderr.String())
		}
		if strings.Contains(stdout.String(), "missing credential") {
			t.Fatalf("setup reported a missing credential for the provider id %q:\n%s", id, stdout.String())
		}
	}
}

// The setup knows which provider ids the environment cannot address, and it
// refuses them by the same contract the configuration uses.
func TestSetupKnowsTheProviderIDsTheEnvironmentCannotAddress(t *testing.T) {
	cfg := config.Config{Providers: map[string]config.Provider{
		"commandcode": {},
		"foo-bar":     {},
		"a_h_b":       {},
		"FooBar":      {},
	}}
	invalid := invalidProviderIDs(cfg)
	if len(invalid) != 2 || invalid[0] != "FooBar" || invalid[1] != "a_h_b" {
		t.Fatalf("invalid provider ids = %v, want FooBar and a_h_b", invalid)
	}
}

// The secrets file holds credentials: it is readable by its owner only.
func TestSetupWritesTheSecretsFileForItsOwnerOnly(t *testing.T) {
	secrets, out := setupPaths(t)
	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)

	info, err := os.Stat(secrets)
	if err != nil {
		t.Fatalf("stat the secrets file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the mode of the secrets file is %v, want 0600", info.Mode().Perm())
	}
}

// A rerun is a no-op: the credentials of the first run stay, so a rotated
// credential is never silently replaced.
func TestSetupRerunKeepsTheCredentials(t *testing.T) {
	secrets, out := setupPaths(t)
	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	first := readSecrets(t, secrets)

	stdout.Reset()
	stderr.Reset()
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	second := readSecrets(t, secrets)
	for name, value := range first {
		if second[name] != value {
			t.Fatalf("the rerun changed %s", name)
		}
	}
	if !strings.Contains(stdout.String(), "0 provisioned") {
		t.Fatalf("the rerun provisioned something:\n%s", stdout.String())
	}
}

// A credential an operator manages survives a rerun: setup never overwrites
// what is already there.
func TestSetupKeepsAnExistingSecret(t *testing.T) {
	secrets, out := setupPaths(t)
	if err := os.WriteFile(secrets, []byte("QUOTA_ROUTER_AUTH__TOKEN=operator-token\n"), 0o600); err != nil {
		t.Fatalf("write the secrets file: %v", err)
	}
	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)

	values := readSecrets(t, secrets)
	if values["QUOTA_ROUTER_AUTH__TOKEN"] != "operator-token" {
		t.Fatalf("the operator's token was replaced: %q", values["QUOTA_ROUTER_AUTH__TOKEN"])
	}
	if values["BIFROST_VIRTUAL_KEY"] == "" {
		t.Fatal("the missing credential was not provisioned")
	}
}

// The values of the credentials never reach the output: a setup run is a
// thing an operator reads in a terminal and pastes into a ticket.
func TestSetupDoesNotPrintTheCredentials(t *testing.T) {
	secrets, out := setupPaths(t)
	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)

	values := readSecrets(t, secrets)
	for name, value := range values {
		if value == "" {
			continue
		}
		if strings.Contains(stdout.String(), value) || strings.Contains(stderr.String(), value) {
			t.Fatalf("the value of %s reached the output", name)
		}
	}
}

// A provider credential in the environment is a credential the deployment
// has: setup reports nothing that is missing.
func TestSetupAcceptsAProviderCredentialFromTheEnvironment(t *testing.T) {
	secrets, out := setupPaths(t)
	t.Setenv("QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY", "provider-key")
	t.Setenv("QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY", "provider-key")
	t.Setenv("COMMANDCODE_API_KEY_A", "account-key")
	// The catalogue of the deployment names a MiniMax instance, and the
	// gateway reads the key of the account of that instance.
	t.Setenv("MINIMAX_API_KEY_A", "account-key")
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("setup failed although every credential is set:\n%s\n%s", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "missing credential") {
		t.Fatalf("setup reported a missing credential:\n%s", stdout.String())
	}
}

// A partial failure leaves a recoverable state: the credentials are written,
// the failure is reported, and the next run finishes the job.
func TestSetupRecoversFromAPartialFailure(t *testing.T) {
	secrets, out := setupPaths(t)
	var stdout, stderr bytes.Buffer

	code := setup([]string{
		"--secrets", secrets,
		"--source", filepath.Join(t.TempDir(), "missing.yaml"),
		"--out", out,
	}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("setup reported success although the canonical configuration is missing")
	}
	if !strings.Contains(stderr.String(), "canonical configuration") {
		t.Fatalf("the failure does not name the missing configuration:\n%s", stderr.String())
	}
	if len(readSecrets(t, secrets)) == 0 {
		t.Fatal("the credentials were not written: a failed run leaves nothing to recover from")
	}

	stdout.Reset()
	stderr.Reset()
	code = setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("the recovery run reported success although the provider credentials are missing:\n%s", stdout.String())
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("the recovery run did not write the gateway configuration: %v", err)
	}
}

// The generated configuration is the projection of the canonical source, and
// the check proves it: a hand edit of the generated file fails.
func TestSetupChecksTheGeneratedConfiguration(t *testing.T) {
	secrets, out := setupPaths(t)
	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)

	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read the generated configuration: %v", err)
	}
	if err := os.WriteFile(out, bytes.Replace(body, []byte(`"providers"`), []byte(`"providerS"`), 1), 0o644); err != nil {
		t.Fatalf("edit the generated configuration: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out, "--check"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("the check accepted a configuration that is not the projection of the catalogue")
	}
	if !strings.Contains(stderr.String(), "projection") {
		t.Fatalf("the check does not say what is wrong:\n%s", stderr.String())
	}
}

// The smoke check verifies both authentications of a running deployment: the
// bearer token of the controller and the virtual key of the gateway.
func TestSetupSmokeChecksBothAuthentications(t *testing.T) {
	secrets, out := setupPaths(t)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer controller-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gateway-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// The provider of the deployment has no credential: the answer is a
		// provider error, which is not an authentication failure.
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()

	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	// The deployment the check talks to uses the credentials of the file.
	if err := os.WriteFile(secrets, []byte(
		"QUOTA_ROUTER_AUTH__TOKEN=controller-token\nBIFROST_VIRTUAL_KEY=gateway-key\n"), 0o600); err != nil {
		t.Fatalf("write the secrets file: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code := setup([]string{
		"--secrets", secrets,
		"--source", canonicalSource(t),
		"--out", out,
		"--smoke",
		"--allow-missing",
		"--controller-url", controller.URL,
		"--gateway-url", gateway.URL,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("the smoke check failed:\n%s\n%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "the controller accepts") || !strings.Contains(stdout.String(), "the gateway accepts") {
		t.Fatalf("the smoke check did not verify both authentications:\n%s", stdout.String())
	}
}

// A deployment that refuses the credential it was provisioned with is not
// ready, and the check says which of the two refused.
func TestSetupSmokeCheckFailsClosed(t *testing.T) {
	secrets, out := setupPaths(t)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer controller.Close()

	if err := os.WriteFile(secrets, []byte(
		"QUOTA_ROUTER_AUTH__TOKEN=controller-token\nBIFROST_VIRTUAL_KEY=gateway-key\n"), 0o600); err != nil {
		t.Fatalf("write the secrets file: %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := setup([]string{
		"--secrets", secrets,
		"--source", canonicalSource(t),
		"--out", out,
		"--smoke",
		"--allow-missing",
		"--controller-url", controller.URL,
	}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("the smoke check reported success although the controller refused the token")
	}
	if !strings.Contains(stderr.String(), "controller") {
		t.Fatalf("the failure does not name the controller:\n%s", stderr.String())
	}
}

// gitRepo builds a repository with committed files, so a test can ask git
// about a file that is tracked.
func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	commands := [][]string{
		{"init"},
		{"add", "."},
		{"-c", "user.email=setup@example.com", "-c", "user.name=setup", "commit", "-m", "initial"},
	}
	for _, args := range commands {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	return dir
}

// A secrets file that git tracks holds a credential in the history of the
// repository. The check runs on every run, not only on the run that generates
// a value: a file that already holds both credentials is refused as well.
func TestSetupRefusesATrackedSecretsFile(t *testing.T) {
	dir := gitRepo(t, map[string]string{
		".env": "QUOTA_ROUTER_AUTH__TOKEN=operator-token\nBIFROST_VIRTUAL_KEY=operator-key\n",
	})
	secrets := filepath.Join(dir, ".env")
	out := filepath.Join(t.TempDir(), "bifrost-config.json")
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("setup reported success although the secrets file is tracked by git")
	}
	if !strings.Contains(stderr.String(), "not ignored by git") {
		t.Fatalf("the failure does not name the reason:\n%s", stderr.String())
	}
}

// Git that cannot answer is not an answer that says the file is safe: the
// check fails instead of passing the file through.
func TestSetupFailsWhenGitCannotBeRun(t *testing.T) {
	secrets, out := setupPaths(t)
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("setup reported success although git could not be run")
	}
	if !strings.Contains(stderr.String(), "git") {
		t.Fatalf("the failure does not name git:\n%s", stderr.String())
	}
}

// The secrets file holds credentials: it is readable by its owner only. The
// mode of a write applies to the file it creates, so an existing file with a
// wider mode is narrowed on its own.
func TestSetupNarrowsThePermissionsOfAnExistingSecretsFile(t *testing.T) {
	secrets, out := setupPaths(t)
	if err := os.WriteFile(secrets, []byte(
		"QUOTA_ROUTER_AUTH__TOKEN=operator-token\nBIFROST_VIRTUAL_KEY=operator-key\n"), 0o644); err != nil {
		t.Fatalf("write the secrets file: %v", err)
	}
	var stdout, stderr bytes.Buffer
	setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)

	info, err := os.Stat(secrets)
	if err != nil {
		t.Fatalf("stat the secrets file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the mode of the secrets file is %v, want 0600", info.Mode().Perm())
	}
	values := readSecrets(t, secrets)
	if values["QUOTA_ROUTER_AUTH__TOKEN"] != "operator-token" {
		t.Fatalf("the operator's token was lost: %q", values["QUOTA_ROUTER_AUTH__TOKEN"])
	}
}

// A write that fails halfway leaves the credentials that were there alone:
// the new content is prepared in a temporary file and put in place with a
// rename.
func TestAFailedWriteKeepsTheCredentialsThatWereThere(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the permissions of a directory do not stop the root from writing in it")
	}
	dir := t.TempDir()
	secrets := filepath.Join(dir, ".env")
	body := "QUOTA_ROUTER_AUTH__TOKEN=operator-token\nBIFROST_VIRTUAL_KEY=operator-key\n"
	if err := os.WriteFile(secrets, []byte(body), 0o600); err != nil {
		t.Fatalf("write the secrets file: %v", err)
	}
	// The directory cannot be written in, so the temporary file of the write
	// cannot be created.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("narrow the directory: %v", err)
	}
	defer os.Chmod(dir, 0o700)
	out := filepath.Join(t.TempDir(), "bifrost-config.json")
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("setup reported success although the secrets file could not be written")
	}
	kept, err := os.ReadFile(secrets)
	if err != nil {
		t.Fatalf("read the secrets file: %v", err)
	}
	if string(kept) != body {
		t.Fatalf("the failed write changed the secrets file: %q", string(kept))
	}
}

// A secrets file that is a symlink is not replaced: the link may point at the
// file another tool writes.
func TestSetupRefusesASymlinkedSecretsFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "credentials")
	if err := os.WriteFile(target, []byte(
		"QUOTA_ROUTER_AUTH__TOKEN=operator-token\nBIFROST_VIRTUAL_KEY=operator-key\n"), 0o600); err != nil {
		t.Fatalf("write the credentials: %v", err)
	}
	secrets := filepath.Join(dir, ".env")
	if err := os.Symlink(target, secrets); err != nil {
		t.Fatalf("link the secrets file: %v", err)
	}
	out := filepath.Join(t.TempDir(), "bifrost-config.json")
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("setup reported success although the secrets file is a symlink")
	}
	if !strings.Contains(stderr.String(), "symlink") {
		t.Fatalf("the failure does not name the reason:\n%s", stderr.String())
	}
}

// Two setup runs at the same time would generate two different sets of
// credentials and the deployment would run with the ones of the run that
// lost. The second run is refused instead.
func TestSetupRefusesASecondRunThatHoldsTheLock(t *testing.T) {
	secrets, out := setupPaths(t)
	if err := os.WriteFile(secrets+".lock", nil, 0o600); err != nil {
		t.Fatalf("write the lock: %v", err)
	}
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("setup reported success although another run holds the lock")
	}
	if !strings.Contains(stderr.String(), "lock") {
		t.Fatalf("the failure does not name the reason:\n%s", stderr.String())
	}
}

// The smoke check verifies both authentications: a check that did not verify
// the virtual key of the gateway verified half of the deployment, and it is
// not a check that reports success.
func TestTheSmokeCheckFailsWithoutAModelInTheScope(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer controller-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	var stdout bytes.Buffer

	err := smokeCheck(setupOptions{controller: controller.URL, gateway: "http://127.0.0.1:1"},
		secretsFile{values: map[string]string{
			"QUOTA_ROUTER_AUTH__TOKEN": "controller-token",
			"BIFROST_VIRTUAL_KEY":      "gateway-key",
		}}, map[string]any{}, &stdout)
	if err == nil {
		t.Fatal("the smoke check reported success although the virtual key was not checked")
	}
	if !strings.Contains(err.Error(), "scope") {
		t.Fatalf("the failure does not name the reason: %v", err)
	}
}

// A gateway that refuses the provisioned virtual key is not ready: the check
// fails and says which of the two refused.
func TestTheSmokeCheckFailsWhenTheGatewayRefusesTheVirtualKey(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer controller-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gateway-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()
	var stdout bytes.Buffer

	document := map[string]any{"governance": map[string]any{"virtual_keys": []any{
		map[string]any{"provider_configs": []any{
			map[string]any{"allowed_models": []string{"model-a"}},
		}},
	}}}
	err := smokeCheck(setupOptions{controller: controller.URL, gateway: gateway.URL},
		secretsFile{values: map[string]string{
			"QUOTA_ROUTER_AUTH__TOKEN": "controller-token",
			"BIFROST_VIRTUAL_KEY":      "wrong-key",
		}}, document, &stdout)
	if err == nil {
		t.Fatal("the smoke check reported success although the gateway refused the virtual key")
	}
	if !strings.Contains(err.Error(), "gateway") {
		t.Fatalf("the failure does not name the gateway: %v", err)
	}
}

// A gateway that accepts a request without the virtual key does not
// authenticate it: the check fails.
func TestTheSmokeCheckFailsWhenTheGatewayAcceptsEveryKey(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer controller-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()
	var stdout bytes.Buffer

	document := map[string]any{"governance": map[string]any{"virtual_keys": []any{
		map[string]any{"provider_configs": []any{
			map[string]any{"allowed_models": []string{"model-a"}},
		}},
	}}}
	err := smokeCheck(setupOptions{controller: controller.URL, gateway: gateway.URL},
		secretsFile{values: map[string]string{
			"QUOTA_ROUTER_AUTH__TOKEN": "controller-token",
			"BIFROST_VIRTUAL_KEY":      "gateway-key",
		}}, document, &stdout)
	if err == nil {
		t.Fatal("the smoke check reported success although the gateway accepts a request without a key")
	}
	if !strings.Contains(err.Error(), "without the virtual key") {
		t.Fatalf("the failure does not name the reason: %v", err)
	}
}

// A secrets file in a repository that ignores it is accepted: the run
// provisions the credentials and reports the missing provider ones.
func TestSetupAcceptsASecretsFileThatGitIgnores(t *testing.T) {
	dir := gitRepo(t, map[string]string{".gitignore": ".env\n"})
	secrets := filepath.Join(dir, ".env")
	out := filepath.Join(t.TempDir(), "bifrost-config.json")
	var stdout, stderr bytes.Buffer

	code := setup([]string{"--secrets", secrets, "--source", canonicalSource(t), "--out", out}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("setup failed although the credentials are missing:\n%s\n%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "provider credential") {
		t.Fatalf("the failure does not name the missing credentials:\n%s", stderr.String())
	}
	if len(readSecrets(t, secrets)) != len(internalCredentials) {
		t.Fatalf("the credentials were not written: %v", readSecrets(t, secrets))
	}
}

// The document of a deployment whose virtual key has a model in its scope.
func scopedDocument() map[string]any {
	return map[string]any{"governance": map[string]any{"virtual_keys": []any{
		map[string]any{"provider_configs": []any{
			map[string]any{"allowed_models": []string{"model-a"}},
		}},
	}}}
}

// The environment wins over the secrets file: the check has to use the
// value the deployment really uses, or it reports a healthy deployment as
// broken.
func TestTheSmokeCheckUsesTheCredentialOfTheEnvironment(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()

	t.Setenv("QUOTA_ROUTER_AUTH__TOKEN", "env-token")
	t.Setenv("BIFROST_VIRTUAL_KEY", "env-key")
	secrets := secretsFile{values: map[string]string{
		"QUOTA_ROUTER_AUTH__TOKEN": "file-token",
		"BIFROST_VIRTUAL_KEY":      "file-key",
	}}
	var stdout bytes.Buffer
	if err := smokeCheck(setupOptions{controller: controller.URL, gateway: gateway.URL}, secrets, scopedDocument(), &stdout); err != nil {
		t.Fatalf("the smoke check failed although the deployment uses the credentials of the environment: %v", err)
	}
}

// One credential comes from the environment and the other one from the
// secrets file: the check uses the value of each of them.
func TestTheSmokeCheckMixesTheEnvironmentAndTheSecretsFile(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer file-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()

	t.Setenv("QUOTA_ROUTER_AUTH__TOKEN", "")
	t.Setenv("BIFROST_VIRTUAL_KEY", "env-key")
	secrets := secretsFile{values: map[string]string{
		"QUOTA_ROUTER_AUTH__TOKEN": "file-token",
		"BIFROST_VIRTUAL_KEY":      "file-key",
	}}
	var stdout bytes.Buffer
	if err := smokeCheck(setupOptions{controller: controller.URL, gateway: gateway.URL}, secrets, scopedDocument(), &stdout); err != nil {
		t.Fatalf("the smoke check failed although the deployment uses the credentials of the environment and of the file: %v", err)
	}
}

// Without a variable in the environment the value of the secrets file is the
// value of the deployment.
func TestTheSmokeCheckUsesTheSecretsFileWhenTheEnvironmentIsEmpty(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer file-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer file-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()

	t.Setenv("QUOTA_ROUTER_AUTH__TOKEN", "")
	t.Setenv("BIFROST_VIRTUAL_KEY", "")
	secrets := secretsFile{values: map[string]string{
		"QUOTA_ROUTER_AUTH__TOKEN": "file-token",
		"BIFROST_VIRTUAL_KEY":      "file-key",
	}}
	var stdout bytes.Buffer
	if err := smokeCheck(setupOptions{controller: controller.URL, gateway: gateway.URL}, secrets, scopedDocument(), &stdout); err != nil {
		t.Fatalf("the smoke check failed although the deployment uses the credentials of the file: %v", err)
	}
}

// A credential that is nowhere to be found is a failure of the check: it
// cannot verify the authentication, and it says so without naming the value.
func TestTheSmokeCheckFailsWithoutACredential(t *testing.T) {
	t.Setenv("QUOTA_ROUTER_AUTH__TOKEN", "")
	t.Setenv("BIFROST_VIRTUAL_KEY", "")
	var stdout bytes.Buffer
	err := smokeCheck(setupOptions{controller: "http://127.0.0.1:1", gateway: "http://127.0.0.1:1"},
		secretsFile{values: map[string]string{}}, scopedDocument(), &stdout)
	if err == nil {
		t.Fatal("the smoke check reported success although no credential was set")
	}
	if !strings.Contains(err.Error(), "controller token") {
		t.Fatalf("the failure does not name the credential: %v", err)
	}
}

// The diagnostics of the check never carry the value of a credential.
func TestTheSmokeCheckDoesNotPrintTheCredentials(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer controller.Close()

	t.Setenv("QUOTA_ROUTER_AUTH__TOKEN", "")
	t.Setenv("BIFROST_VIRTUAL_KEY", "")
	secrets := secretsFile{values: map[string]string{
		"QUOTA_ROUTER_AUTH__TOKEN": "secret-token",
		"BIFROST_VIRTUAL_KEY":      "secret-key",
	}}
	var stdout bytes.Buffer
	err := smokeCheck(setupOptions{controller: controller.URL, gateway: "http://127.0.0.1:1"}, secrets, scopedDocument(), &stdout)
	if err == nil {
		t.Fatal("the smoke check reported success although the controller refused the token")
	}
	for _, secret := range []string{"secret-token", "secret-key"} {
		if strings.Contains(err.Error(), secret) || strings.Contains(stdout.String(), secret) {
			t.Fatalf("the diagnostics carry the value of a credential: %v %s", err, stdout.String())
		}
	}
}
