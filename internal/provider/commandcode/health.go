package commandcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
)

const (
	// DefaultBaseURL is the documented Command Code inference base URL. It is
	// also the base of the only documented health probe, so an operator who
	// configures a key needs no URL to get an observation.
	DefaultBaseURL = "https://api.commandcode.ai/provider/v1"

	// HealthSource names the endpoint the health observation comes from. It is
	// an inference-endpoint listing, not a quota source: what it says is that
	// the provider answers and accepts the credential, never how much
	// subscription quota is left.
	HealthSource = "GET https://api.commandcode.ai/provider/v1/models"

	// modelsPath is the documented model listing, appended to the base URL.
	modelsPath = "/models"

	// healthHost is the only origin permitted to receive the provider key.
	// Loopback is the one other accepted origin, so a test or a local
	// interposer needs no production backdoor.
	healthHost = "api.commandcode.ai"

	// maxBody bounds the answer this probe reads. The listing is a few
	// hundred kilobytes at most and the body is not parsed, so the read is
	// capped and the rest of the answer is dropped.
	maxBody = 1 << 20
)

// errUnsafeOrigin means the configured endpoint would carry the provider key to
// an origin that is not the documented Command Code host.
var errUnsafeOrigin = errors.New("health endpoint is not the documented Command Code host")

// probe performs one bounded health request and reports what it established.
//
// The signal is the answer itself: the listing needs no inference and no
// balance, so a 2xx means the provider is reachable and accepts the credential.
// Everything else is unavailable, with the reason that says which failure it
// was - a provider that answered badly must not carry traffic.
func (a *Adapter) probe(ctx context.Context) (quota.Health, quota.HealthReason) {
	status, err := a.get(ctx)
	if err != nil {
		return quota.Unavailable, transportReason(err)
	}
	switch {
	case status >= 200 && status < 300:
		return quota.Healthy, quota.ReasonNone
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return quota.Unavailable, quota.ReasonAuthFailed
	case status == http.StatusTooManyRequests:
		// A rate-limited provider would answer every routed request with the
		// same limit, so it is excluded until a later probe succeeds.
		return quota.Unavailable, quota.ReasonRateLimited
	case status >= 300 && status < 400:
		// A redirect is not an answer the probe may use: the key is never
		// sent to the place it points at.
		return quota.Unavailable, quota.ReasonServerError
	default:
		return quota.Unavailable, quota.ReasonServerError
	}
}

// get performs the request and reads a bounded body.
func (a *Adapter) get(ctx context.Context) (int, error) {
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+string(a.Key))
	res, err := a.client().Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	// The body carries no signal, but it is drained so the connection can be
	// reused, and it is bounded so a provider cannot stream an answer
	// forever.
	if _, err := io.Copy(io.Discard, io.LimitReader(res.Body, maxBody)); err != nil {
		return 0, err
	}
	return res.StatusCode, nil
}

// client is the HTTP client the probe uses.
//
// It never follows a redirect. A redirect would carry the provider key to
// another origin, and Go keeps the Authorization header for a host that is a
// subdomain of the first one - so a redirect could hand the key to an origin
// the origin check never saw. The transport and the timeouts of a configured
// client are kept; only the redirect rule is replaced. A redirect is then an
// answer like any other, and a 3xx is a failed probe.
func (a *Adapter) client() *http.Client {
	client := http.Client{}
	if a.Client != nil {
		client = *a.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

// url is the documented model listing of the configured base URL.
func (a *Adapter) url() string {
	return trimBase(a.BaseURL) + modelsPath
}

// trimBase removes the trailing slash, so a base URL and the path joined to
// it never produce a doubled slash.
func trimBase(raw string) string {
	return strings.TrimSuffix(strings.TrimSpace(raw), "/")
}

// checkOrigin reports whether raw may receive the provider key: the documented
// Command Code host on https, or a loopback address for tests and local
// interposition. The URL is never echoed, because a base URL can carry
// userinfo.
func checkOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return fmt.Errorf("providers.%s.base_url: %w", Provider, errUnsafeOrigin)
	}
	if loopback(u.Hostname()) {
		return nil
	}
	if u.Scheme != "https" || u.Host != healthHost {
		return fmt.Errorf("providers.%s.base_url: %w", Provider, errUnsafeOrigin)
	}
	return nil
}

// loopback reports whether host is a local address.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// transportReason distinguishes a deadline from an unreachable host. Both make
// the provider unavailable; only the reason tells an operator which one it was.
func transportReason(err error) quota.HealthReason {
	if errors.Is(err, context.DeadlineExceeded) {
		return quota.ReasonTimeout
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return quota.ReasonTimeout
	}
	return quota.ReasonUnreachable
}
