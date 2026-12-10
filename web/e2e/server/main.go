// Command server is a test-only harness for the operator UI smoke test. It
// serves the real embedded UI and management handlers without starting the
// poller, store, or any provider client.
package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/gazon1/quota-router/internal/admin"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/server"
)

func main() {
	enabled := true
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"m": {Model: "p/m", Deployment: "p/m", Enabled: &enabled, ContextLimit: 4096},
	}
	if err := cfg.Validate(); err != nil {
		log.Fatal(err)
	}

	dir, err := os.MkdirTemp("", "quota-router-ui-smoke-")
	if err != nil {
		log.Fatal(err)
	}
	operatorPath := filepath.Join(dir, "operator.json")
	cfg.Admin.ConfigPath = operatorPath
	svc, err := admin.NewService(cfg, operatorPath)
	if err != nil {
		log.Fatal(err)
	}

	token := os.Getenv("ADMIN_TOKEN")
	if token == "" {
		token = "operator-secret"
	}
	handler := server.New(nil, server.Options{Config: cfg, Admin: svc, AdminToken: token}).Handler()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("LISTEN http://%s/admin/\n", ln.Addr().String())

	httpServer := &http.Server{Handler: handler}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		httpServer.Close()
	}()

	err = httpServer.Serve(ln)
	os.RemoveAll(dir)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
