// Command bifrost-config projects the canonical Go catalogue into the
// configuration of the Bifrost gateway.
//
// The gateway configuration is generated, never edited: the generator writes
// the document and --check proves that the committed document is what the
// catalogue produces today.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gazon1/quota-router/internal/bifrostconfig"
	"github.com/gazon1/quota-router/internal/config"
)

func main() {
	var (
		configPath = flag.String("config", "", "path of the canonical controller configuration (default: the configuration the controller reads)")
		out        = flag.String("out", "", "path of the generated Bifrost configuration")
		check      = flag.Bool("check", false, "compare the generated configuration with the file at --out instead of writing it")
		providers  = flag.String("providers", "", "comma-separated providers the gateway serves (every provider of the catalogue when empty)")
		controller = flag.String("controller-url", bifrostconfig.DefaultOptions().ControllerURL, "base URL of the Controller")
		usageURL   = flag.String("usage-url", bifrostconfig.DefaultOptions().UsageURL, "usage endpoint of the Controller")
		tokenEnv   = flag.String("token-env", bifrostconfig.DefaultOptions().TokenEnv, "environment variable that holds the token of the Controller")
		virtualKey = flag.String("virtual-key-env", bifrostconfig.DefaultOptions().VirtualKeyEnv, "environment variable that holds the virtual key of the gateway")
		outboxPath = flag.String("outbox-path", bifrostconfig.DefaultOptions().OutboxPath, "directory of the durable spool of the usage events")
		reqTimeout = flag.Int("request-timeout", bifrostconfig.DefaultOptions().RequestTimeoutSeconds, "timeout of one request to a provider, in seconds")
	)
	flag.Parse()

	if *out == "" {
		fatal(fmt.Errorf("--out is required"))
	}
	if *configPath != "" {
		// The loader reads the file the environment names, so the generator
		// reads exactly the file it was pointed at.
		if err := os.Setenv(config.ConfigFileEnv, *configPath); err != nil {
			fatal(err)
		}
	}
	cfg, err := config.Load()
	if err != nil {
		fatal(err)
	}
	document, err := bifrostconfig.Generate(cfg, bifrostconfig.Options{
		ProviderIDs:           splitProviders(*providers),
		ControllerURL:         *controller,
		UsageURL:              *usageURL,
		TokenEnv:              *tokenEnv,
		VirtualKeyEnv:         *virtualKey,
		OutboxPath:            *outboxPath,
		RequestTimeoutSeconds: *reqTimeout,
	})
	if err != nil {
		fatal(err)
	}
	payload, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		fatal(err)
	}
	payload = append(payload, '\n')

	if *check {
		committed, err := os.ReadFile(*out)
		if err != nil {
			fatal(err)
		}
		if !bytes.Equal(bytes.TrimSpace(committed), bytes.TrimSpace(payload)) {
			fatal(fmt.Errorf("%s is not the projection of the catalogue; run the generator", *out))
		}
		fmt.Printf("%s is the projection of the catalogue\n", *out)
		return
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fatal(err)
	}
	if err := os.WriteFile(*out, payload, 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("wrote %s\n", *out)
}

// splitProviders reads the comma-separated list of the providers the gateway
// serves. An empty list is the list of every provider of the catalogue.
func splitProviders(value string) []string {
	var out []string
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "bifrost-config: %v\n", err)
	os.Exit(1)
}
