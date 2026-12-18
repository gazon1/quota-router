package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// controller is the stand-in of the controller: it answers the routing
// request and the readback of the decision, and it counts the calls.
type controller struct {
	selectStatus int
	readStatus   int
	selects      int
	readbacks    int
	deployment   string
	session      string
}

func (c *controller) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/routing/select", func(w http.ResponseWriter, r *http.Request) {
		c.selects++
		if c.selectStatus != 0 && c.selectStatus != http.StatusOK {
			w.WriteHeader(c.selectStatus)
			_, _ = w.Write([]byte(`{"error":{"code":"refused","message":"no route"}}`))
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		c.session, _ = req["session_id"].(string)
		_, _ = w.Write([]byte(`{"decision":{"decision_id":"dec-1","selected_alias":"fast","selected_provider":"minimax"}}`))
	})
	mux.HandleFunc("GET /v1/alias/decisions/{id}", func(w http.ResponseWriter, r *http.Request) {
		c.readbacks++
		if c.readStatus != 0 && c.readStatus != http.StatusOK {
			w.WriteHeader(c.readStatus)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"decision not found for this session"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"document_version":1,"chosen_deployment":"` + c.deployment + `","decision_id":"dec-1","session_id":"` + c.session + `"}`))
	})
	return mux
}

// gateway is the stand-in of the gateway: it records what the injector sent
// and answers with a fixed body.
type gateway struct {
	calls   int
	headers http.Header
	model   string
}

func (g *gateway) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.calls++
		g.headers = r.Header.Clone()
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.model = body.Model
		_, _ = w.Write([]byte(`{"id":"chat-1"}`))
	})
}

// fixture starts the two stand-ins and returns the injector that talks to
// them.
func fixture(t *testing.T, c *controller) (*agent.Injector, *gateway) {
	t.Helper()
	ctrl := httptest.NewServer(c.handler())
	t.Cleanup(ctrl.Close)
	gw := &gateway{}
	server := httptest.NewServer(gw.handler())
	t.Cleanup(server.Close)
	return &agent.Injector{
		ControllerURL: ctrl.URL,
		GatewayURL:    server.URL,
		VirtualKey:    "vk-1",
		SessionID:     "session-1",
	}, gw
}

// The request the client sent, with the model the client named.
const chatBody = `{"model":"fast","messages":[{"role":"user","content":"ping"}]}`

// The injector asks for one decision, reads it back and hands the request to
// the gateway with the identity of the decision and the virtual key.
func TestInjectCarriesTheDecisionAndTheVirtualKey(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, gw := fixture(t, c)

	req, err := injector.Inject(context.Background(), []byte(chatBody), "")
	require.NoError(t, err)

	assert.Equal(t, "dec-1", req.Header.Get(agent.DecisionHeader))
	assert.Equal(t, "session-1", req.Header.Get(agent.SessionHeader))
	assert.Equal(t, "vk-1", req.Header.Get(agent.VirtualKeyHeader))
	assert.Equal(t, 1, c.selects)
	assert.Equal(t, 1, c.readbacks)

	// The model of the request is the deployment the decision names: the
	// gateway resolves the provider and the model from it.
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 1, gw.calls)
	assert.Equal(t, "minimax-account-a/MiniMax-M2.7", gw.model)
}

// The client may name its own session; the decision is bound to it.
func TestInjectUsesTheSessionOfTheClient(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	_, err := injector.Inject(context.Background(), []byte(chatBody), "session-of-the-client")
	require.NoError(t, err)
	assert.Equal(t, "session-of-the-client", c.session)
}

// A controller that refuses the request fails closed: no decision, no
// dispatch.
func TestInjectFailsClosedWhenTheControllerRefuses(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			c := &controller{selectStatus: status, deployment: "minimax-account-a/MiniMax-M2.7"}
			injector, gw := fixture(t, c)
			_, err := injector.Inject(context.Background(), []byte(chatBody), "")
			require.Error(t, err)
			assert.Equal(t, 0, gw.calls, "a refused request reached the gateway")
		})
	}
}

// A decision that cannot be read back fails closed: the injector has no
// registry of its own that could name the deployment.
func TestInjectFailsClosedWhenTheDecisionCannotBeReadBack(t *testing.T) {
	c := &controller{readStatus: http.StatusNotFound, deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, gw := fixture(t, c)
	_, err := injector.Inject(context.Background(), []byte(chatBody), "")
	require.Error(t, err)
	assert.Equal(t, 0, gw.calls, "an unreadable decision reached the gateway")
}

// A body without a model names no route: the request is refused before the
// controller is asked.
func TestInjectRefusesARequestWithoutAModel(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, gw := fixture(t, c)
	_, err := injector.Inject(context.Background(), []byte(`{"messages":[]}`), "")
	require.Error(t, err)
	assert.Equal(t, 0, c.selects)
	assert.Equal(t, 0, gw.calls)
}

// The local endpoint answers the client: the answer of the gateway is passed
// on, and a request that cannot carry a decision never reaches the gateway.
func TestServeHTTPForwardsTheAnswerOfTheGateway(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, gw := fixture(t, c)
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, gw.calls)
}

func TestServeHTTPRefusesWithoutADecision(t *testing.T) {
	c := &controller{selectStatus: http.StatusConflict, deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, gw := fixture(t, c)
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, 0, gw.calls, "a refused request reached the gateway")
}

// The capabilities of the request are the ones the client describes: they
// are the hard requirements of the selection.
func TestInjectDescribesTheCapabilitiesOfTheRequest(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/routing/select", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Capabilities struct {
				Streaming     bool `json:"streaming"`
				ToolCalling   bool `json:"tool_calling"`
				StructuredOut bool `json:"structured_output"`
			} `json:"capabilities"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		assert.True(t, req.Capabilities.Streaming)
		assert.True(t, req.Capabilities.ToolCalling)
		assert.True(t, req.Capabilities.StructuredOut)
		_, _ = w.Write([]byte(`{"decision":{"decision_id":"dec-1","selected_alias":"fast"}}`))
	})
	mux.HandleFunc("GET /v1/alias/decisions/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"document_version":1,"chosen_deployment":"minimax-account-a/MiniMax-M2.7","decision_id":"dec-1","session_id":"session-1"}`))
	})
	ctrl := httptest.NewServer(mux)
	defer ctrl.Close()
	gw := &gateway{}
	server := httptest.NewServer(gw.handler())
	defer server.Close()
	injector := &agent.Injector{ControllerURL: ctrl.URL, GatewayURL: server.URL, SessionID: "session-1"}

	body := `{"model":"fast","stream":true,"tools":[{"type":"function"}],"response_format":{"type":"json_object"}}`
	_, err := injector.Inject(context.Background(), []byte(body), "")
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// The lifecycle of the transport: the control plane of the injector is
// bounded, and the inference hop is free to stream.
// ---------------------------------------------------------------------------

// observedDeadline is what the injector asked of one request: the deadline it
// carries, if it carries one.
type observedDeadline struct {
	path string
	has  bool
	// until is the time left on the deadline. It is meaningless when the
	// request carries no deadline.
	until time.Duration
}

// observingTransport watches the requests of the injector: the deadline every
// request carries, and the response bodies that were opened and closed.
type observingTransport struct {
	base      http.RoundTripper
	deadlines chan observedDeadline
	// closed reports every body that was closed, so a test can wait for the
	// close instead of guessing when it happened.
	closed chan struct{}
	opens  atomic.Int32
	closes atomic.Int32
}

// countingBody counts the bodies that were closed.
type countingBody struct {
	io.ReadCloser
	closes *atomic.Int32
	closed chan struct{}
}

func (b *countingBody) Close() error {
	b.closes.Add(1)
	select {
	case b.closed <- struct{}{}:
	default:
	}
	return b.ReadCloser.Close()
}

func (t *observingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, ok := r.Context().Deadline()
	observed := observedDeadline{path: r.URL.Path, has: ok}
	if ok {
		observed.until = time.Until(deadline)
	}
	select {
	case t.deadlines <- observed:
	default:
	}
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	t.opens.Add(1)
	resp.Body = &countingBody{ReadCloser: resp.Body, closes: &t.closes, closed: t.closed}
	return resp, nil
}

// newObservingTransport returns a transport that watches the requests and the
// bodies of the injector.
func newObservingTransport() *observingTransport {
	return &observingTransport{
		base:      http.DefaultTransport,
		deadlines: make(chan observedDeadline, 16),
		closed:    make(chan struct{}, 16),
	}
}

// streamingGateway is the stand-in of a gateway that answers with a body that
// arrives in parts: the first part is written as soon as the request arrives,
// the second one only when the test releases it. A test can therefore observe
// the stream while the answer is still open.
type streamingGateway struct {
	calls atomic.Int32
	// firstSent is closed when the first part was written.
	firstSent chan struct{}
	// release is closed by the test to let the second part go.
	release chan struct{}
	// cancelled is closed when the caller went away.
	cancelled chan struct{}
	// fail makes the answer die after the first part.
	fail       atomic.Bool
	once       sync.Once
	cancelOnce sync.Once
}

func newStreamingGateway() *streamingGateway {
	return &streamingGateway{
		firstSent: make(chan struct{}),
		release:   make(chan struct{}),
		cancelled: make(chan struct{}),
	}
}

func (g *streamingGateway) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.calls.Add(1)
		// The body is read first: a server that never reads the body of the
		// request cannot see that the client went away.
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flush, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: one\n\n"))
		if flush != nil {
			flush.Flush()
		}
		g.once.Do(func() { close(g.firstSent) })
		if !g.fail.Load() {
			select {
			case <-g.release:
			case <-r.Context().Done():
				g.cancelOnce.Do(func() { close(g.cancelled) })
				return
			}
		}
		if g.fail.Load() {
			// The answer dies in the middle: the connection is closed under
			// the client, so the client sees a truncated answer.
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte("data: two\n\n"))
		if flush != nil {
			flush.Flush()
		}
	})
}

// readChunks reads the body of an answer in parts and reports every part, so
// a test can observe a stream while the answer is still open.
func readChunks(r io.Reader) <-chan []byte {
	chunks := make(chan []byte, 16)
	go func() {
		defer close(chunks)
		buf := make([]byte, 64)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				chunks <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	return chunks
}

// The control requests of the injector carry a deadline of their own, and the
// inference hop carries none: a deadline there would cut a streamed answer in
// the middle.
func TestTheControlRequestsAreBoundedAndTheInferenceHopIsNot(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	observed := newObservingTransport()
	injector.HTTP = &http.Client{Transport: observed}
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	seen := map[string]observedDeadline{}
	for i := 0; i < 3; i++ {
		select {
		case observation := <-observed.deadlines:
			seen[observation.path] = observation
		case <-time.After(5 * time.Second):
			t.Fatal("the injector did not make three requests")
		}
	}
	select_, ok := seen["/v1/routing/select"]
	require.True(t, ok, "the injector did not ask for a decision")
	assert.True(t, select_.has, "the routing request carries no deadline of its own")
	assert.LessOrEqual(t, select_.until, 90*time.Second, "the routing request is bounded too loosely")

	readback, ok := seen["/v1/alias/decisions/dec-1"]
	require.True(t, ok, "the injector did not read the decision back")
	assert.True(t, readback.has, "the readback carries no deadline of its own")
	assert.LessOrEqual(t, readback.until, 90*time.Second, "the readback is bounded too loosely")

	inference, ok := seen["/v1/chat/completions"]
	require.True(t, ok, "the injector did not dispatch to the gateway")
	assert.False(t, inference.has, "the inference hop carries a deadline that would cut a stream")
}

// A controller that does not answer fails closed: the control request is
// bounded, and no request reaches the gateway.
func TestTheControlRequestFailsClosedWhenTheControllerDoesNotAnswer(t *testing.T) {
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/routing/select", func(w http.ResponseWriter, r *http.Request) {
		// The controller never answers: the injector must not wait forever.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	ctrl := httptest.NewServer(mux)
	defer ctrl.Close()
	defer close(release)
	gw := &gateway{}
	server := httptest.NewServer(gw.handler())
	defer server.Close()
	injector := &agent.Injector{ControllerURL: ctrl.URL, GatewayURL: server.URL, SessionID: "session-1"}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := injector.Inject(ctx, []byte(chatBody), "")
	require.Error(t, err)
	assert.True(t, errors.Is(err, agent.ErrControllerUnavailable), "error = %v", err)
	assert.Equal(t, 0, gw.calls, "a request without a decision reached the gateway")
}

// The answer of the gateway arrives in parts, and the client sees the first
// part while the answer is still open: the injector does not read the whole
// answer before it writes it.
func TestTheStreamArrivesIncrementally(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	gw := newStreamingGateway()
	upstream := httptest.NewServer(gw.handler())
	defer upstream.Close()
	injector.GatewayURL = upstream.URL
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()

	chunks := readChunks(resp.Body)
	select {
	case chunk := <-chunks:
		assert.Contains(t, string(chunk), "data: one", "the first part of the answer is not the one the gateway wrote")
	case <-time.After(5 * time.Second):
		t.Fatal("the first part of the answer did not arrive")
	}
	// The second part is still held by the gateway: the answer is open, and
	// the client already has the first part.
	select {
	case chunk := <-chunks:
		t.Fatalf("the answer was written whole before the client read it: %q", chunk)
	case <-time.After(100 * time.Millisecond):
	}

	close(gw.release)
	select {
	case chunk := <-chunks:
		assert.Contains(t, string(chunk), "data: two")
	case <-time.After(5 * time.Second):
		t.Fatal("the second part of the answer did not arrive")
	}
}

// The absolute timeout of the client does not cut a streamed answer: it
// bounds the reading of the body, and a stream lives longer than any fixed
// limit.
func TestALongStreamIsNotCutByTheClientTimeout(t *testing.T) {
	const clientTimeout = 500 * time.Millisecond

	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	// The client of the injector carries a short timeout: the inference hop
	// must not inherit it.
	injector.HTTP = &http.Client{Timeout: clientTimeout}
	gw := newStreamingGateway()
	upstream := httptest.NewServer(gw.handler())
	defer upstream.Close()
	injector.GatewayURL = upstream.URL
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()

	chunks := readChunks(resp.Body)
	select {
	case chunk := <-chunks:
		require.Contains(t, string(chunk), "data: one")
	case <-time.After(5 * time.Second):
		t.Fatal("the first part of the answer did not arrive")
	}
	// The answer outlives the timeout of the client: the gateway holds the
	// second part until the timeout has passed.
	select {
	case chunk, ok := <-chunks:
		if !ok {
			t.Fatal("the stream was cut by the timeout of the client")
		}
		t.Fatalf("the answer arrived before the timeout of the client: %q", chunk)
	case <-time.After(3 * clientTimeout):
	}

	close(gw.release)
	select {
	case chunk, ok := <-chunks:
		require.True(t, ok, "the stream was cut by the timeout of the client")
		assert.Contains(t, string(chunk), "data: two")
	case <-time.After(5 * time.Second):
		t.Fatal("the second part of the answer did not arrive")
	}
}

// The cancellation of the client reaches the gateway before the answer
// arrived: the request of the gateway ends with the request of the client.
func TestTheCancellationReachesTheGatewayBeforeTheAnswer(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	gw := newStreamingGateway()
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gw.calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		gw.cancelOnce.Do(func() { close(gw.cancelled) })
	}))
	defer upstream.Close()
	injector.GatewayURL = upstream.URL
	server := httptest.NewServer(injector)
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	// The answer of the gateway never comes, so the request of the client
	// is made in the background: the test cancels it while it waits.
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			server.URL+"/v1/chat/completions", strings.NewReader(chatBody))
		if err != nil {
			done <- err
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()

	<-started
	cancel()
	select {
	case <-gw.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancellation of the client did not reach the gateway")
	}
	assert.Equal(t, int32(1), gw.calls.Load(), "the request was sent again")
	select {
	case err := <-done:
		assert.Error(t, err, "the request of the client was not cancelled")
	case <-time.After(5 * time.Second):
		t.Fatal("the request of the client did not end")
	}
}

// The cancellation of the client reaches the gateway while the stream is
// open: the stream ends with the request of the client.
func TestTheCancellationReachesTheGatewayWhileTheStreamIsOpen(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	gw := newStreamingGateway()
	upstream := httptest.NewServer(gw.handler())
	defer upstream.Close()
	injector.GatewayURL = upstream.URL
	server := httptest.NewServer(injector)
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		server.URL+"/v1/chat/completions", strings.NewReader(chatBody))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	chunks := readChunks(resp.Body)
	select {
	case chunk := <-chunks:
		require.Contains(t, string(chunk), "data: one")
	case <-time.After(5 * time.Second):
		t.Fatal("the first part of the answer did not arrive")
	}

	cancel()
	select {
	case <-gw.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancellation of the client did not reach the gateway")
	}
}

// A gateway that dies in the middle of the answer does not get a second
// request: the answer is truncated and the dispatch is not repeated.
func TestAGatewayFailureAfterAPartialAnswerIsNotRetried(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	gw := newStreamingGateway()
	gw.fail.Store(true)
	upstream := httptest.NewServer(gw.handler())
	defer upstream.Close()
	injector.GatewayURL = upstream.URL
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "data: one")
	assert.NotContains(t, string(body), "data: two", "the dead answer was completed")
	assert.Equal(t, int32(1), gw.calls.Load(), "the request was sent again")
}

// Every body of the injector is closed: the control answers and the answer of
// the gateway.
func TestEveryResponseBodyIsClosed(t *testing.T) {
	c := &controller{deployment: "minimax-account-a/MiniMax-M2.7"}
	injector, _ := fixture(t, c)
	observed := newObservingTransport()
	injector.HTTP = &http.Client{Transport: observed}
	server := httptest.NewServer(injector)
	defer server.Close()

	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	assert.Equal(t, int32(3), observed.opens.Load(), "the injector did not make three requests")
	// The answer of the gateway is closed when the handler of the injector
	// is over, and the handler is over a moment after the client read the
	// last part of the answer: the test waits for the close instead of
	// racing it.
	for i := 0; i < 3; i++ {
		select {
		case <-observed.closed:
		case <-time.After(5 * time.Second):
			t.Fatalf("a response body was left open: %d of %d were closed",
				observed.closes.Load(), observed.opens.Load())
		}
	}
	assert.Equal(t, observed.opens.Load(), observed.closes.Load(), "a response body was left open")
}

// ---------------------------------------------------------------------------
// The version of the decision document and the shape of the request.
// ---------------------------------------------------------------------------

// decisionController is a stand-in of the controller that serves a decision
// document of its own: the tests need documents that differ in the version
// and in the fields they carry.
func decisionController(t *testing.T, document string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/routing/select", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"decision":{"decision_id":"dec-1","selected_alias":"fast","selected_provider":"minimax"}}`))
	})
	mux.HandleFunc("GET /v1/alias/decisions/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(document))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// The decision document carries the version of its schema. The injector
// understands one version only: a document of another version describes a
// contract the injector does not know, and dispatching on it would be a
// guess. Such a document is refused before the gateway is asked.
func TestTheDecisionDocumentMustCarryTheSupportedVersion(t *testing.T) {
	tests := []struct {
		name     string
		document string
		wantErr  bool
	}{
		{
			name:     "the supported version",
			document: `{"document_version":1,"chosen_deployment":"minimax-account-a/MiniMax-M2.7","decision_id":"dec-1","session_id":"session-1"}`,
			wantErr:  false,
		},
		{
			name:     "no version at all",
			document: `{"chosen_deployment":"minimax-account-a/MiniMax-M2.7","decision_id":"dec-1","session_id":"session-1"}`,
			wantErr:  true,
		},
		{
			name:     "the version zero",
			document: `{"document_version":0,"chosen_deployment":"minimax-account-a/MiniMax-M2.7","decision_id":"dec-1","session_id":"session-1"}`,
			wantErr:  true,
		},
		{
			name:     "an unknown version",
			document: `{"document_version":2,"chosen_deployment":"minimax-account-a/MiniMax-M2.7","decision_id":"dec-1","session_id":"session-1"}`,
			wantErr:  true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := decisionController(t, test.document)
			gw := &gateway{}
			server := httptest.NewServer(gw.handler())
			defer server.Close()
			injector := &agent.Injector{
				ControllerURL: ctrl.URL,
				GatewayURL:    server.URL,
				VirtualKey:    "vk-1",
				SessionID:     "session-1",
			}

			req, err := injector.Inject(context.Background(), []byte(chatBody), "")
			if test.wantErr {
				require.Error(t, err, "a document of an unknown version was accepted")
				assert.Equal(t, 0, gw.calls, "a document of an unknown version reached the gateway")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, req)
			assert.Equal(t, 0, gw.calls, "the request was sent to the gateway by itself")
		})
	}
}

// The streaming capability of a request is the one the client describes: a
// boolean, or nothing at all. A value of another shape is not a request the
// injector may guess about, so it is refused before the controller is asked.
func TestTheRequestDescribesTheStreamingCapability(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		streaming bool
		wantErr   bool
	}{
		{name: "stream true", body: `{"model":"fast","stream":true}`, streaming: true},
		{name: "stream false", body: `{"model":"fast","stream":false}`, streaming: false},
		{name: "no stream at all", body: `{"model":"fast"}`, streaming: false},
		{name: "stream as a string", body: `{"model":"fast","stream":"true"}`, wantErr: true},
		{name: "stream as a number", body: `{"model":"fast","stream":1}`, wantErr: true},
		{name: "stream as an object", body: `{"model":"fast","stream":{}}`, wantErr: true},
		{name: "stream as an array", body: `{"model":"fast","stream":[]}`, wantErr: true},
		{name: "stream as null", body: `{"model":"fast","stream":null}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selects := 0
			var described struct {
				Streaming bool `json:"streaming"`
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /v1/routing/select", func(w http.ResponseWriter, r *http.Request) {
				selects++
				var req struct {
					Capabilities struct {
						Streaming bool `json:"streaming"`
					} `json:"capabilities"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				described.Streaming = req.Capabilities.Streaming
				_, _ = w.Write([]byte(`{"decision":{"decision_id":"dec-1","selected_alias":"fast"}}`))
			})
			mux.HandleFunc("GET /v1/alias/decisions/{id}", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"document_version":1,"chosen_deployment":"minimax-account-a/MiniMax-M2.7","decision_id":"dec-1","session_id":"session-1"}`))
			})
			ctrl := httptest.NewServer(mux)
			defer ctrl.Close()
			gw := &gateway{}
			server := httptest.NewServer(gw.handler())
			defer server.Close()
			injector := &agent.Injector{ControllerURL: ctrl.URL, GatewayURL: server.URL, SessionID: "session-1"}

			_, err := injector.Inject(context.Background(), []byte(test.body), "")
			if test.wantErr {
				require.Error(t, err, "a request with a broken stream field was accepted")
				assert.Equal(t, 0, selects, "a broken request reached the controller")
				assert.Equal(t, 0, gw.calls, "a broken request reached the gateway")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, selects)
			assert.Equal(t, test.streaming, described.Streaming, "the controller was asked for the wrong capabilities")
		})
	}
}
