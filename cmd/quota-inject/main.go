// Command quota-inject is the local decision injector of the Bifrost path
// (issue #275).
//
// It is a thin transport adapter in front of the gateway: every request of a
// generic OpenAI-compatible client gets a decision of the controller, and the
// request is handed to the gateway with the identity of that decision and the
// virtual key of the deployment. It selects no route, it knows no quota and no
// key pool, and it has no fallback: a request that cannot carry a decision of
// the controller is refused before it reaches a provider.
//
// Usage:
//
//	quota-inject -config deploy/injector.example.yaml
//
// The credentials are read from the environment (QUOTA_ROUTER_AUTH__TOKEN and
// BIFROST_VIRTUAL_KEY), never from the configuration file.
//
// See docs/agent-integration.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/settings"
	"go.yaml.in/yaml/v3"
)

// configuration is the file of the injector: the addresses of the deployment
// and the session of the injector. The credentials are not in it: they are in
// the environment of the process, so the file of the injector can be committed.
type configuration struct {
	// ControllerURL is the root of the controller, for example
	// http://127.0.0.1:8080.
	ControllerURL string `yaml:"controller_url"`
	// GatewayURL is the root of the gateway, for example
	// http://127.0.0.1:8081.
	GatewayURL string `yaml:"gateway_url"`
	// Listen is the address the injector answers on. The loopback is the
	// default and the only bound the deployment publishes: the injector
	// holds the credentials of the deployment and it asks the controller
	// for a decision on its own, so an address that is not the loopback of
	// the host is refused before the listener is opened.
	Listen string `yaml:"listen"`
	// SessionID is the session of the requests that carry no session of
	// their own.
	SessionID string `yaml:"session_id"`
}

// The environment of the credentials of the deployment.
const (
	tokenEnv      = "QUOTA_ROUTER_AUTH__TOKEN"
	virtualKeyEnv = "BIFROST_VIRTUAL_KEY"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "quota-inject: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	path := flag.String("config", "", "the configuration file of the injector")
	flag.Parse()

	if *path == "" {
		return errors.New("the configuration file of the injector is required (-config)")
	}
	payload, err := os.ReadFile(*path)
	if err != nil {
		return fmt.Errorf("read the configuration: %w", err)
	}
	var configuration configuration
	if err := yaml.Unmarshal(payload, &configuration); err != nil {
		return fmt.Errorf("parse the configuration: %w", err)
	}
	if configuration.ControllerURL == "" || configuration.GatewayURL == "" {
		return errors.New("the configuration names no controller or no gateway")
	}
	if configuration.Listen == "" {
		configuration.Listen = "127.0.0.1:8082"
	}
	// The check of the address is before the listener is opened: an external
	// interface is never published, not even for a moment.
	if err := validateLoopbackListenAddress(configuration.Listen); err != nil {
		return err
	}
	if configuration.SessionID == "" {
		configuration.SessionID = "local-injector"
	}

	injector := &agent.Injector{
		ControllerURL: configuration.ControllerURL,
		Token:         settings.Secret(os.Getenv(tokenEnv)),
		GatewayURL:    configuration.GatewayURL,
		VirtualKey:    settings.Secret(os.Getenv(virtualKeyEnv)),
		SessionID:     configuration.SessionID,
	}

	server := &http.Server{
		Addr:              configuration.Listen,
		Handler:           http.HandlerFunc(injector.ServeHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	listener, err := net.Listen("tcp", configuration.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", configuration.Listen, err)
	}
	// The signal is handled after the listener is open, so the port of the
	// injector is known before the run is announced.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}()

	fmt.Printf("the injector listens on %s and forwards to the gateway %s\n",
		listener.Addr(), configuration.GatewayURL)
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// validateLoopbackListenAddress refuses an address that is not the loopback
// of the host.
//
// The injector is a local sidecar of the deployment: it holds the token of
// the controller and the virtual key of the gateway, it asks the controller
// for a decision on its own, and it dispatches with the credentials of the
// deployment. A client that reaches it from the network would therefore
// spend the quota of the deployment without presenting a credential of its
// own, so the injector answers on the loopback of the host and on nothing
// else.
//
// The host of the address must be the literal of a loopback IP. A hostname
// is refused without a name resolution: a name can point at an external
// interface, and the boundary of the injector must not depend on a resolver.
// The address is never repaired: a configuration that is refused stays
// refused.
func validateLoopbackListenAddress(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("the address of the injector %q is not a host and a port: %w; "+
			"the injector answers on the loopback of the host only, for example 127.0.0.1:8082",
			address, err)
	}
	if host == "" {
		return fmt.Errorf("the address of the injector %q names no host: "+
			"the injector answers on the loopback of the host only, for example 127.0.0.1:8082",
			address)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("the address of the injector %q names a host that is not an IP address: "+
			"the injector answers on the loopback of the host only, for example 127.0.0.1:8082",
			address)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("the address of the injector %q is not the loopback of the host: "+
			"the injector answers on the loopback of the host only, for example 127.0.0.1:8082",
			address)
	}
	if number, err := strconv.Atoi(port); err != nil || number < 0 || number > 65535 {
		return fmt.Errorf("the address of the injector %q names no valid port: "+
			"the injector answers on the loopback of the host only, for example 127.0.0.1:8082",
			address)
	}
	return nil
}
