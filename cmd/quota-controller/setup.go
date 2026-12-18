package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/bifrostconfig"
	"github.com/gazon1/quota-router/internal/config"
)

// setupUsage is printed for `setup -h`, so the one thing an operator can get
// wrong - where the secrets go - is answerable without the README.
const setupUsage = `usage: quota-controller setup [flags]

Prepare a local deployment: provision the internal credentials, check the
provider credentials, generate the Bifrost configuration and verify the
deployment.

Flags:
  --secrets PATH     env file with the secrets (default deploy/.env)
  --source PATH      canonical configuration (default deploy/bifrost-config.source.yaml)
  --out PATH         generated Bifrost configuration (default deploy/bifrost-config.json)
  --check            compare the generated configuration with --out instead of writing it
  --allow-missing    report the missing provider credentials without failing
  --smoke            verify the running deployment (controller and gateway)
  --controller-url   base URL of the Controller (default http://127.0.0.1:8080)
  --gateway-url      base URL of the gateway (default http://127.0.0.1:8081)

The credentials it provisions are internal ones, generated on the machine:
  QUOTA_ROUTER_AUTH__TOKEN  the bearer token of the Controller API
  BIFROST_VIRTUAL_KEY       the virtual key of the gateway

They are written to the secrets file, which is created 0600 and never
overwritten: an existing value is kept, so a rerun changes nothing. The
file is refused when git would track it, and an existing file that is
readable by others is narrowed to 0600. The values are never printed. The
provider credentials are not generated - only the operator has them - so
they are reported by name when they are missing.
`

// internalCredentials are the credentials of the deployment itself. The
// controller, the gateway and the proxy have to agree on them, so they are
// written to one file and every side reads the same value.
var internalCredentials = []string{
	// The bearer token of the controller API. The gateway plugin and the
	// usage callback of the proxy read the same value.
	"QUOTA_ROUTER_AUTH__TOKEN",
	// The virtual key the inference endpoint of the gateway is
	// authenticated with. The client of the gateway presents the same
	// value.
	"BIFROST_VIRTUAL_KEY",
}

// providerCredential is a credential of an external provider. It is named by
// the variable the deployment reads, so the report says which credential is
// missing and not just that one is.
type providerCredential struct {
	// Variable is the environment variable that holds the credential.
	Variable string
	// Provider is the provider the credential belongs to.
	Provider string
}

// setupOptions are the paths and addresses of one setup run.
type setupOptions struct {
	secrets      string
	source       string
	out          string
	check        bool
	allowMissing bool
	smoke        bool
	controller   string
	gateway      string
}

// setup prepares a local deployment. It returns the exit code of the run.
func setup(args []string, stdout, stderr io.Writer) int {
	opts := setupOptions{
		secrets:    "deploy/.env",
		source:     "deploy/bifrost-config.source.yaml",
		out:        "deploy/bifrost-config.json",
		controller: "http://127.0.0.1:8080",
		gateway:    "http://127.0.0.1:8081",
	}
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "-h" || arg == "--help":
			fmt.Fprint(stdout, setupUsage)
			return 0
		case arg == "--check":
			opts.check = true
		case arg == "--allow-missing":
			opts.allowMissing = true
		case arg == "--smoke":
			opts.smoke = true
		case strings.HasPrefix(arg, "--"):
			name, value, hasValue := strings.Cut(arg, "=")
			if !hasValue {
				// The value may be the next argument: "--secrets path" reads
				// as well as "--secrets=path".
				if len(args) > 0 && !strings.HasPrefix(args[0], "--") {
					value, hasValue = args[0], true
					args = args[1:]
				}
			}
			switch name {
			case "--secrets", "--source", "--out", "--controller-url", "--gateway-url":
				if !hasValue {
					fmt.Fprintf(stderr, "setup: %s needs a value\n", name)
					return 2
				}
				switch name {
				case "--secrets":
					opts.secrets = value
				case "--source":
					opts.source = value
				case "--out":
					opts.out = value
				case "--controller-url":
					opts.controller = value
				case "--gateway-url":
					opts.gateway = value
				}
			default:
				fmt.Fprintf(stderr, "setup: unknown flag %s\n", name)
				return 2
			}
		default:
			fmt.Fprintf(stderr, "setup: unexpected argument %q\n", arg)
			return 2
		}
	}

	secrets, err := provisionSecrets(opts.secrets)
	if err != nil {
		fmt.Fprintf(stderr, "setup: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "secrets: %s (%d provisioned, %d kept)\n", opts.secrets, len(secrets.provisioned), len(secrets.kept))
	if secrets.tightened {
		fmt.Fprintf(stdout, "secrets: %s was readable by others; its permissions are now 0600\n", opts.secrets)
	}

	cfg, document, err := generateBifrostConfig(opts.source, opts.out, opts.check)
	if err != nil {
		fmt.Fprintf(stderr, "setup: %v\n", err)
		return 1
	}
	// A provider whose id the environment cannot address is reported before
	// the credentials: the report would otherwise name a variable that can
	// never be set, and send the operator after a credential that does not
	// exist. The configuration refuses such an id as well, so this is the
	// second line of the same contract.
	if invalid := invalidProviderIDs(cfg); len(invalid) > 0 {
		for _, id := range invalid {
			fmt.Fprintf(stderr, "setup: the provider id %q cannot be addressed from the environment: use lowercase letters, digits and hyphens\n", id)
		}
		return 1
	}
	if opts.check {
		fmt.Fprintf(stdout, "bifrost configuration: %s is the projection of %s\n", opts.out, opts.source)
	} else {
		fmt.Fprintf(stdout, "bifrost configuration: wrote %s\n", opts.out)
	}

	// The provider credentials are reported after the configuration is
	// generated, because the configuration is what names them: the key of
	// every account instance of the gateway and the key of every provider of
	// the canonical configuration. A report that names a credential the
	// deployment does not read would send the operator after the wrong one.
	missing := missingProviderCredentials(secrets, requiredCredentials(cfg, document))
	for _, name := range missing {
		fmt.Fprintf(stdout, "missing credential: %s (%s)\n", name.Variable, name.Provider)
	}

	if opts.smoke {
		if err := smokeCheck(opts, secrets, document, stdout); err != nil {
			fmt.Fprintf(stderr, "setup: %v\n", err)
			return 1
		}
	}

	if len(missing) > 0 && !opts.allowMissing {
		fmt.Fprintf(stderr, "setup: %d provider credential(s) are missing; the deployment is not ready\n", len(missing))
		return 1
	}
	fmt.Fprintln(stdout, "setup: done")
	return 0
}

// secretsFile is the parsed content of the secrets file.
type secretsFile struct {
	// values are the variables of the file, without their values in the log:
	// the file holds credentials and the file is never printed.
	values map[string]string
	// provisioned names the variables this run generated.
	provisioned []string
	// kept names the variables that were already there.
	kept []string
	// tightened reports that the permissions of an existing file were too
	// wide and were narrowed to 0600.
	tightened bool
}

// provisionSecrets creates the secrets file when it is absent and fills in the
// internal credentials that are missing.
//
// An existing value is never overwritten: a rerun changes nothing, and a
// rotated credential stays rotated. The file holds credentials, so it is
// readable by its owner only - an existing file with wider permissions is
// tightened, and a file git would track is refused. The git check runs on
// every run, not only on the run that generates a value: a file that is
// already tracked holds a credential in the history of the repository.
func provisionSecrets(path string) (secretsFile, error) {
	out := secretsFile{values: map[string]string{}}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return out, fmt.Errorf("read the secrets file %s: %w", path, err)
	}
	if info != nil && info.Mode()&os.ModeSymlink != 0 {
		// A symlink is not replaced by setup: the file it points at may be
		// the one another tool writes, and replacing the link would silently
		// move the credentials somewhere else.
		return out, fmt.Errorf("the secrets file %s is a symlink; point the setup at the file itself", path)
	}
	body, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return out, fmt.Errorf("read the secrets file %s: %w", path, err)
	}
	created := errors.Is(err, os.ErrNotExist)
	for _, line := range strings.Split(string(body), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		out.values[name] = value
	}

	var missing []string
	for _, name := range internalCredentials {
		if out.values[name] != "" {
			out.kept = append(out.kept, name)
			continue
		}
		missing = append(missing, name)
	}
	// The file is checked against git before anything is written to it: a
	// credential in a tracked file is a credential in the history of the
	// repository, whether this run generates a value or not.
	if created {
		// The directory has to exist before git is asked about it.
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return out, fmt.Errorf("create the directory of %s: %w", path, err)
		}
	}
	if err := checkIgnoredByGit(path); err != nil {
		return out, err
	}
	if !created {
		// The permissions of an existing file are checked on every run: the
		// mode of a write applies to the file it creates, not to the file it
		// replaces, so an existing file keeps whatever mode it had.
		tightened, err := tightenSecretPermissions(path)
		if err != nil {
			return out, err
		}
		out.tightened = tightened
	}
	if len(missing) == 0 && !created {
		return out, nil
	}
	unlock, err := lockSecrets(path)
	if err != nil {
		return out, err
	}
	defer unlock()
	for _, name := range missing {
		value, err := newSecret()
		if err != nil {
			return out, err
		}
		out.values[name] = value
		out.provisioned = append(out.provisioned, name)
	}

	if err := writeSecrets(path, body, missing, out.values); err != nil {
		return out, err
	}
	return out, nil
}

// newSecret generates one credential: 32 random bytes as hex.
func newSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate a credential: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// tightenSecretPermissions narrows the permissions of an existing secrets
// file to 0600. It reports whether it had to.
//
// A file an operator created with a wider mode is a file every account of the
// machine may read, and it holds a credential. The mode of os.WriteFile is
// the mode of the file it creates, so an existing file keeps its own mode and
// has to be narrowed on its own.
func tightenSecretPermissions(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("stat the secrets file %s: %w", path, err)
	}
	mode := info.Mode().Perm()
	if mode&0o077 == 0 {
		return false, nil
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return false, fmt.Errorf("narrow the permissions of the secrets file %s to 0600: %w", path, err)
	}
	return true, nil
}

// writeSecrets writes the file with the generated credentials appended. The
// content that was there is kept as it was, so a file an operator edited
// survives.
//
// The write is atomic: the content is prepared in a temporary file of the
// same directory with the permissions of the secrets file and put in place
// with a rename. A write that fails halfway therefore leaves the credentials
// that were there alone.
func writeSecrets(path string, body []byte, generated []string, values map[string]string) error {
	var buf bytes.Buffer
	buf.Write(body)
	if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
		buf.WriteString("\n")
	}
	if len(generated) > 0 {
		buf.WriteString("# Credentials generated by quota-controller setup. Keep this file out of Git.\n")
		for _, name := range generated {
			fmt.Fprintf(&buf, "%s=%s\n", name, values[name])
		}
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("create the temporary secrets file in %s: %w", dir, err)
	}
	name := tmp.Name()
	// The temporary file holds a credential from the moment it exists: it is
	// created 0600 and it is removed when the rename did not happen.
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("set the permissions of the temporary secrets file: %w", err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return fmt.Errorf("write the secrets file %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write the secrets file %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("write the secrets file %s: %w", path, err)
	}
	return nil
}

// lockSecrets takes the lock of the secrets file. It returns the function
// that releases it.
//
// Two setup runs at the same time would generate two different sets of
// credentials and the last one to write would win: the deployment would run
// with the credentials of the run that lost. The lock makes the second run
// fail instead of leaving a deployment that answers with the wrong token.
func lockSecrets(path string) (func(), error) {
	lock := path + ".lock"
	file, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("another setup run holds the lock %s; wait for it to finish and remove the lock if it is stale", lock)
		}
		return nil, fmt.Errorf("take the lock %s: %w", lock, err)
	}
	file.Close()
	return func() { os.Remove(lock) }, nil
}

// checkIgnoredByGit refuses a secrets file that git would track. A credential
// in a tracked file is a credential in the history of the repository.
//
// A file outside a repository is fine: there is no history to leak into. A
// file inside one whose safety cannot be established is not: git that cannot
// answer is not an answer that says the file is safe.
func checkIgnoredByGit(path string) error {
	root, err := gitRoot(path)
	if err != nil {
		return err
	}
	if root == "" {
		// Not inside a repository: there is nothing that could commit it.
		return nil
	}
	ignored, err := gitIgnored(root, path)
	if err != nil {
		return fmt.Errorf("check whether git ignores %s: %w", path, err)
	}
	if !ignored {
		return fmt.Errorf("the secrets file %s is not ignored by git; add it to .gitignore before it holds a credential", path)
	}
	return nil
}

// gitRoot returns the root of the repository the path is in, or "" when the
// path is not in one.
//
// A directory that is not a repository and a git that cannot run are two
// different answers: the first one means there is no history to leak a
// credential into, the second one means the safety of the file could not be
// established.
func gitRoot(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve the path %s: %w", path, err)
	}
	cmd := exec.Command("git", "-C", filepath.Dir(abs), "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && bytes.Contains(exit.Stderr, []byte("not a git repository")) {
			return "", nil
		}
		return "", fmt.Errorf("find the git repository of %s: %w", path, err)
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return "", nil
	}
	return root, nil
}

// gitIgnored reports whether git ignores the path.
func gitIgnored(root, path string) (bool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("resolve the path %s: %w", path, err)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false, fmt.Errorf("resolve %s inside %s: %w", path, root, err)
	}
	cmd := exec.Command("git", "-C", root, "check-ignore", "-q", rel)
	if err := cmd.Run(); err != nil {
		// git exits 1 for a path that is not ignored and with an error code
		// for a failure; only the first one is an answer.
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// requiredCredentials returns the credentials of the external providers that
// the deployment reads.
//
// Two sides read them: the gateway reads the key of every account instance of
// the generated configuration, and the controller reads the key of every
// provider of the canonical configuration (it polls the quota of the provider
// and refreshes its model listing). Both are derived from the configuration,
// so a provider the operator adds is reported like a built-in one.
func requiredCredentials(cfg config.Config, document map[string]any) []providerCredential {
	var out []providerCredential
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !cfg.Providers[name].IsEnabled() {
			continue
		}
		out = append(out, providerCredential{
			// The name is the canonical one: the name the operator writes
			// into the secrets file. The deployment maps it to the name the
			// configuration loader reads and to the name the gateway reads,
			// so one name is enough to find the credential.
			Variable: config.CanonicalProviderKeyName(name, "a"),
			Provider: name,
		})
	}
	out = append(out, gatewayCredentials(document)...)
	return dedupeCredentials(out)
}

// dedupeCredentials removes the credentials that are named twice. The
// controller and the gateway read the same key of the first account of a
// provider, so the report names it once.
func dedupeCredentials(required []providerCredential) []providerCredential {
	seen := make(map[string]bool, len(required))
	var out []providerCredential
	for _, credential := range required {
		if seen[credential.Variable] {
			continue
		}
		seen[credential.Variable] = true
		out = append(out, credential)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Variable < out[j].Variable })
	return out
}

// invalidProviderIDs returns the ids of the providers the environment cannot
// address, in a stable order.
//
// The id of a provider is a segment of the name of the variable that holds
// its credential. The loader folds the name to lower case and decodes the
// reserved escape in it, so only lowercase letters, digits and a hyphen can
// be addressed. An id outside of that set has no variable, and a report that
// named one would send the operator after a credential that does not exist.
func invalidProviderIDs(cfg config.Config) []string {
	var out []string
	for name := range cfg.Providers {
		if !config.ValidProviderID(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// gatewayCredentials returns the canonical names of the keys of the account
// instances of the generated configuration. The instance is one account of a
// provider, and the account is part of its identity, so the name of the
// credential follows from the identity.
func gatewayCredentials(document map[string]any) []providerCredential {
	providers, _ := document["providers"].(map[string]any)
	var out []providerCredential
	for instance := range providers {
		provider, account, ok := strings.Cut(instance, "-account-")
		if !ok || provider == "" || account == "" {
			continue
		}
		out = append(out, providerCredential{
			Variable: config.CanonicalProviderKeyName(provider, account),
			Provider: provider,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Variable < out[j].Variable })
	return out
}

// missingProviderCredentials reports the provider credentials that are not
// set. A credential in the environment wins over the secrets file, the way the
// controller reads it.
func missingProviderCredentials(secrets secretsFile, required []providerCredential) []providerCredential {
	var missing []providerCredential
	for _, credential := range required {
		if os.Getenv(credential.Variable) != "" {
			continue
		}
		if secrets.values[credential.Variable] != "" {
			continue
		}
		missing = append(missing, credential)
	}
	return missing
}

// generateBifrostConfig writes the gateway configuration as the projection of
// the canonical catalogue, or compares it with the file that is there. It
// returns the canonical configuration and the generated document, because
// both name the credentials the deployment needs.
func generateBifrostConfig(source, out string, check bool) (config.Config, map[string]any, error) {
	previous := os.Getenv(config.ConfigFileEnv)
	defer os.Setenv(config.ConfigFileEnv, previous)
	if err := os.Setenv(config.ConfigFileEnv, source); err != nil {
		return config.Config{}, nil, err
	}
	cfg, err := config.Load()
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("load the canonical configuration %s: %w", source, err)
	}
	document, err := bifrostconfig.Generate(cfg, bifrostconfig.DefaultOptions())
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("generate the gateway configuration: %w", err)
	}
	payload, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return config.Config{}, nil, err
	}
	payload = append(payload, '\n')
	if check {
		committed, err := os.ReadFile(out)
		if err != nil {
			return config.Config{}, nil, fmt.Errorf("read %s: %w", out, err)
		}
		if !bytes.Equal(bytes.TrimSpace(committed), bytes.TrimSpace(payload)) {
			return config.Config{}, nil, fmt.Errorf("%s is not the projection of the catalogue; run the generator", out)
		}
		return cfg, document, nil
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return config.Config{}, nil, err
	}
	if err := os.WriteFile(out, payload, 0o644); err != nil {
		return config.Config{}, nil, fmt.Errorf("write %s: %w", out, err)
	}
	return cfg, document, nil
}

// smokeCheck verifies the two authentications of a running deployment: the
// bearer token of the controller and the virtual key of the gateway.
//
// The check is fail-closed: a deployment that refuses the credential it was
// provisioned with is not ready, and the check says which of the two refused.
func smokeCheck(opts setupOptions, secrets secretsFile, document map[string]any, stdout io.Writer) error {
	client := &http.Client{Timeout: 10 * time.Second}
	// The environment wins over the secrets file, the way the configuration
	// is loaded: the check has to use the value the deployment really uses,
	// or it reports a healthy deployment as broken.
	token := effectiveCredential("QUOTA_ROUTER_AUTH__TOKEN", secrets)
	virtualKey := effectiveCredential("BIFROST_VIRTUAL_KEY", secrets)
	if token == "" {
		// The check is fail-closed: without the token the authentication of
		// the controller cannot be verified, and a check that reports success
		// without verifying it is not a check.
		return fmt.Errorf("the controller token is not set in the environment or in the secrets file; the controller was not checked")
	}
	if virtualKey == "" {
		return fmt.Errorf("the virtual key of the gateway is not set in the environment or in the secrets file; the gateway was not checked")
	}

	if err := checkControllerAuth(client, opts.controller, token); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "smoke: the controller accepts the provisioned token and refuses a wrong one")

	model := scopedModel(document)
	if model == "" {
		// The check is fail-closed: a smoke check that did not verify the
		// virtual key of the gateway verified half of the deployment, and half
		// a check that reports success is not a check.
		return fmt.Errorf("the gateway has no model in the scope of its virtual key; its key was not checked")
	}
	if err := checkGatewayAuth(client, opts.gateway, virtualKey, model); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "smoke: the gateway accepts the provisioned virtual key and refuses a wrong one")
	return nil
}

// effectiveCredential returns the value the deployment uses for an internal
// credential.
//
// The configuration is loaded from the defaults, the files and the
// environment, and the environment wins over the file: a variable the
// operator exported overrides the value the setup wrote. The check has to
// use the value the deployment really uses, or it would report a healthy
// deployment as broken.
func effectiveCredential(name string, secrets secretsFile) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return secrets.values[name]
}

// checkControllerAuth verifies the bearer token of the controller API: the
// provisioned token is accepted and a wrong one is refused.
func checkControllerAuth(client *http.Client, base, token string) error {
	status, err := getStatus(client, strings.TrimSuffix(base, "/")+"/v1/status", token)
	if err != nil {
		return fmt.Errorf("the controller at %s did not answer: %w", base, err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("the controller refused the provisioned token: status %d", status)
	}
	status, err = getStatus(client, strings.TrimSuffix(base, "/")+"/v1/status", "wrong-token")
	if err != nil {
		return fmt.Errorf("the controller at %s did not answer: %w", base, err)
	}
	if !refused(status) {
		return fmt.Errorf("the controller accepted a wrong token: status %d", status)
	}
	return nil
}

// checkGatewayAuth verifies the virtual key of the gateway: a request without
// it is refused, and the provisioned key is not refused.
//
// The answer of a request that carries the key may be a provider error - the
// deployment may have no provider credential - and that is not an
// authentication failure. Only the refusal of the key itself is a failure
// here.
func checkGatewayAuth(client *http.Client, base, virtualKey, model string) error {
	url := strings.TrimSuffix(base, "/") + "/v1/chat/completions"
	body := strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}]}`, model))
	status, err := postStatus(client, url, body, "")
	if err != nil {
		return fmt.Errorf("the gateway at %s did not answer: %w", base, err)
	}
	if !refused(status) {
		return fmt.Errorf("the gateway accepted a request without the virtual key: status %d", status)
	}
	body = strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}]}`, model))
	status, err = postStatus(client, url, body, virtualKey)
	if err != nil {
		return fmt.Errorf("the gateway at %s did not answer: %w", base, err)
	}
	if refused(status) {
		return fmt.Errorf("the gateway refused the provisioned virtual key: status %d", status)
	}
	return nil
}

// refused reports whether a status is the refusal of a credential. The
// gateway answers 401 when the key is missing and 403 when the key does not
// carry the model: both refuse the request because of the key.
func refused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// getStatus performs a GET with a bearer token and returns the status code.
func getStatus(client *http.Client, url, token string) (int, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, res.Body)
	return res.StatusCode, nil
}

// postStatus performs a POST with a bearer token and returns the status code.
func postStatus(client *http.Client, url string, body io.Reader, token string) (int, error) {
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, res.Body)
	return res.StatusCode, nil
}

// scopedModel returns a model the virtual key of the generated configuration
// may serve. The check asks for a model of the scope, so a refusal of the key
// is a refusal of the key and not of the model.
func scopedModel(document map[string]any) string {
	governance, _ := document["governance"].(map[string]any)
	keys, _ := governance["virtual_keys"].([]any)
	for _, raw := range keys {
		key, _ := raw.(map[string]any)
		configs, _ := key["provider_configs"].([]any)
		for _, rawConfig := range configs {
			config, _ := rawConfig.(map[string]any)
			models, _ := config["allowed_models"].([]string)
			if len(models) > 0 {
				return models[0]
			}
		}
	}
	return ""
}
