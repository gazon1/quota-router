//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gazon1/quota-router/internal/agent"
)

// scenarioNetworkBoundary proves that the deployment publishes its two API
// ports on the loopback only and keeps the rest of its surface inside the
// compose network.
func scenarioNetworkBoundary(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	// The API answers on the host's loopback.
	if !reachable(t, run.cfg.controllerAddr) {
		t.Fatal("the controller API is not reachable on the host's loopback")
	}
	// The proxy is published on the loopback as well.
	if !reachable(t, run.cfg.proxyAddr) {
		t.Error("the proxy is not reachable on the host's loopback")
	}
	// No other host address may reach the API.
	_, port, err := net.SplitHostPort(run.cfg.controllerAddr)
	if err != nil {
		t.Fatalf("split the controller address %q: %v", run.cfg.controllerAddr, err)
	}
	for _, ip := range hostAddresses(t) {
		if reachable(t, net.JoinHostPort(ip.String(), port)) {
			t.Errorf("the controller API is reachable on %s, it must be loopback only", ip)
		}
	}
	// The proxy is loopback only as well.
	_, proxyPort, err := net.SplitHostPort(run.cfg.proxyAddr)
	if err != nil {
		t.Fatalf("split the proxy address %q: %v", run.cfg.proxyAddr, err)
	}
	for _, ip := range hostAddresses(t) {
		if reachable(t, net.JoinHostPort(ip.String(), proxyPort)) {
			t.Errorf("the proxy is reachable on %s, it must be loopback only", ip)
		}
	}
	// The deployment publishes the two API ports and nothing else: the
	// Prometheus endpoint and the provider double stay inside the
	// deployment. The published ports of the project are the only
	// authority on that: a fixed port on the host would be reached by
	// whatever else runs there, so the check would answer about the
	// machine and not about the deployment.
	// Both API ports have to be published, each of them on the address
	// the run checks: a deployment that publishes them elsewhere, or
	// not at all, would leave the checks above talking to whatever else
	// listens on the host.
	published := map[string]string{}
	for _, p := range run.publishedPorts(t) {
		if !strings.HasPrefix(p.host, "127.0.0.1:") {
			t.Errorf("the deployment publishes %q, it must be bound to the loopback", p.host)
		}
		switch p.container {
		case "8080", "4000":
			if _, twice := published[p.container]; twice {
				t.Errorf("the deployment publishes the container port %s more than once", p.container)
			}
			published[p.container] = p.host
		default:
			t.Errorf("the deployment publishes %q, only the two API ports may be published", p.host)
		}
	}
	for container, want := range map[string]string{"8080": run.cfg.controllerAddr, "4000": run.cfg.proxyAddr} {
		got, ok := published[container]
		if !ok {
			t.Errorf("the deployment publishes no port for the container port %s", container)
			continue
		}
		if got != want {
			t.Errorf("the container port %s is published on %q, the run checks %q", container, got, want)
		}
	}
	// From the compose network the API answers, the metrics endpoint does
	// not and the provider double inside the controller does not either:
	// the metrics endpoint carries no token, so it stays on the container's
	// own loopback (docs/metrics.md), and the quota surface belongs to
	// the controller's loopback as well.
	out, err := run.compose(t, "exec", "-T", "litellm", "python3", "-c", networkProbe)
	if err != nil {
		t.Fatalf("the network probe failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "200 0 0") {
		t.Errorf("the network probe returned %q, want the API reachable and neither the metrics endpoint nor the provider double", strings.TrimSpace(out))
	}
}

// scenarioInNetworkAgent runs the agent inside the compose network: the
// second topology of issue #76.
func scenarioInNetworkAgent(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	run.waitQuotaState(t, "AVAILABLE")
	// The second topology of issue #76: the agent runs in the compose
	// network and reaches the deployment through the internal service
	// addresses. A service name does not resolve on the host, so this
	// client has to live inside the network - and it is the same client
	// the host scenarios use, so both paths run the same contract.
	probe := run.buildAgentProbe(t)
	out, err := run.compose(t, "run", "--rm", "--no-deps",
		"-v", probe+":/agent-probe:ro",
		"-e", "E2E_TOKEN="+run.cfg.token,
		"-e", "E2E_PROXY_KEY="+run.cfg.proxyKey,
		"-e", "E2E_PROMPT="+promptMarker,
		"agent")
	if err != nil {
		t.Fatalf("the agent inside the compose network failed: %v\n%s", err, out)
	}
	res := readProbeResult(t, out)
	if res.Alias != alias {
		t.Errorf("the route selected %q, want %q", res.Alias, alias)
	}
	if res.DecisionID == "" || res.RequestID == "" {
		t.Errorf("the route carried no ids: %+v", res)
	}
	if res.Status != http.StatusOK {
		t.Errorf("the proxy answered %d", res.Status)
	}
	if res.Outcome != agent.OutcomeSuccess {
		t.Errorf("the attempt says %q, want %q", res.Outcome, agent.OutcomeSuccess)
	}
	// The decision the agent inside the network took has to be on record:
	// the report reached the controller, not only the proxy.
	if !run.decisionOnRecord(t, ctx, res.DecisionID) {
		t.Errorf("the decision %q of the agent inside the network is not on record", res.DecisionID)
	}
	// The accounting check below needs the ids of this attempt.
	run.ev.networkAgent = res
}

// publisher is one published port as Compose prints it:
// "8080/tcp -> 127.0.0.1:18080".
type publisher struct {
	// container is the port inside the container, "8080".
	container string
	// host is the host side of the binding, "127.0.0.1:18080". It is empty
	// when the container only exposes the port without publishing it.
	host string
}

// publisherPattern matches one published mapping in the Publishers column of
// `docker compose ps`: the container port with its protocol, an arrow and the
// host side of the binding. A container with two mappings of the same port
// prints two of them, and the column is not comma separated.
var publisherPattern = regexp.MustCompile(`(\d+)/\S+ -> (\S+)`)

// publishedPorts lists the host ports the running deployment publishes.
func (r *smokeRun) publishedPorts(t *testing.T) []publisher {
	t.Helper()
	out, err := r.compose(t, "ps", "--format", "{{.Publishers}}")
	if err != nil {
		t.Fatalf("read the published ports: %v\n%s", err, out)
	}
	var all []publisher
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.NewReplacer("[", "", "]", "").Replace(line))
		if line == "" {
			continue
		}
		matches := publisherPattern.FindAllStringSubmatch(line, -1)
		if len(matches) == 0 {
			t.Fatalf("unreadable publisher %q", line)
		}
		for _, m := range matches {
			container, host := m[1], m[2]
			// A container that exposes a port without publishing it has no
			// host side: ":0" is the empty binding Compose prints.
			if host == "" || strings.HasSuffix(host, ":0") {
				continue
			}
			all = append(all, publisher{container: container, host: host})
		}
	}
	return all
}

// hostAddresses lists the host's addresses a published port must not answer
// on: everything but the loopback. The link-local addresses are left out, they
// need a scope to be dialed and say nothing about the publication.
func hostAddresses(t *testing.T) []net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("read the host addresses: %v", err)
	}
	var out []net.IP
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, ipnet.IP)
	}
	return out
}

// networkProbe runs inside the proxy container: it reports the status of the
// controller's API, of its Prometheus endpoint and of the provider double that
// runs inside the controller's own container. The last one must not answer:
// the quota surface belongs to the controller's loopback, not to the network.
const networkProbe = `
import urllib.request, urllib.error
def code(url):
    try:
        with urllib.request.urlopen(url, timeout=5) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception:
        return 0
print(code("http://quota-controller:8080/health"), code("http://quota-controller:9100/metrics"), code("http://quota-controller:8081/health"))
`

// probeResult is what the agent probe reports: the alias the route returned,
// the ids that correlate the route, the call and the report, and the class of
// the attempt.
type probeResult struct {
	Alias      string `json:"alias"`
	Provider   string `json:"provider"`
	DecisionID string `json:"decision_id"`
	RequestID  string `json:"request_id"`
	Status     int    `json:"status"`
	Outcome    string `json:"outcome"`
}

// buildAgentProbe compiles the agent that runs inside the compose network. It
// is a static binary, so it runs in the image the agent service uses.
func (r *smokeRun) buildAgentProbe(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "agent-probe")
	cmd := exec.Command("go", "build", "-tags", "e2e", "-o", out, "./deploy/e2e/agentprobe")
	cmd.Dir = filepath.Join(r.cfg.deployDir, "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the agent probe: %v\n%s", err, b)
	}
	return out
}

// readProbeResult reads the probe's own line out of what compose printed: compose
// writes its own lines around the output of the container.
func readProbeResult(t *testing.T, out string) probeResult {
	t.Helper()
	const marker = "AGENT-PROBE "
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, marker) {
			continue
		}
		var res probeResult
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, marker)), &res); err != nil {
			t.Fatalf("decode the probe result: %v", err)
		}
		return res
	}
	t.Fatalf("the probe printed no result:\n%s", out)
	return probeResult{}
}
