package embed_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/embed"
)

// newConfig returns public path-based config; ServeLocal owns opened resources.
// WO-154: a path-based config for embed tests
func newConfig(t *testing.T, root string) embed.LocalConfig {
	t.Helper()

	return embed.LocalConfig{
		StorePath:    filepath.Join(root, "hivebus.db"),
		ArtifactRoot: filepath.Join(root, "artifacts"),
		AuthDisabled: true,
	}
}

// shortSocketRoot keeps macOS unix-socket paths under the platform limit while
// still using a unique per-test directory.
// WO-155: the test must pass under default macOS temp settings.
func shortSocketRoot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain socket tests use the Unix local-IPC primitive")
	}
	root, err := os.MkdirTemp("/tmp", "hb-")
	if err != nil {
		t.Fatalf("short socket root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

// unixListener binds a Unix domain socket at path. Returns the listener; caller
// closes it and is responsible for unlinking the path (mirrors the real
// embedding contract).
// WO-150: a caller-provided Unix listener
func unixListener(t *testing.T, path string) net.Listener {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("net.Listen unix %s: %v", path, err)
	}
	return ln
}

// WO-150: requests a route over the socket
func unixGet(t *testing.T, socketPath, route string) (int, error) {
	t.Helper()
	return unixGetWithAuth(t, socketPath, route, "")
}

// WO-163: requests a route over the socket with an optional token
func unixGetWithAuth(t *testing.T, socketPath, route string, bearer string) (int, error) {
	t.Helper()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		},
		Timeout: 2 * time.Second,
	}
	req, err := http.NewRequestWithContext(embedRequestContext(t), http.MethodGet, "http://unix"+route, nil)
	if err != nil {
		return 0, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

// WO-163: a signed worker key and its verify key
// WO-424@v2: the key is now made for the role asked, since a signed worker key is refused.
func signedKeyFor(t *testing.T, role string) (string, string) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	claims := struct {
		Subject   string `json:"sub"`
		Role      string `json:"role"`
		ExpiresAt int64  `json:"exp"`
	}{
		Subject:   "embed-" + role,
		Role:      role,
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("Marshal(claims) error = %v", err)
	}
	signature := ed25519.Sign(privateKey, payload)
	return base64.StdEncoding.EncodeToString(publicKey),
		"hbk1." + base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// TestServeOverInjectedUnixListener is the static half: the runtime serves the
// existing routes over a caller-provided Unix listener with no TCP daemon.
// WO-150: serves health and agent routes over a caller's socket
func TestServeOverInjectedUnixListener(t *testing.T) {
	root := shortSocketRoot(t)
	sock := filepath.Join(root, "hb.sock")
	ln := unixListener(t, sock)
	cfg := newConfig(t, root)

	srv, err := embed.ServeLocal(context.Background(), ln, cfg)
	if err != nil {
		t.Fatalf("ServeLocal: %v", err)
	}

	code, err := unixGet(t, sock, "/healthz")
	if err != nil {
		t.Fatalf("healthz over unix socket: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", code)
	}

	// An agent route exists over the injected listener (401/registered, not a
	// connection failure — proves /v0/agents is mounted on this socket).
	code, err = unixGet(t, sock, "/v0/agents/sessions/missing/inbox")
	if err != nil {
		t.Fatalf("agent route over unix socket: %v", err)
	}
	if code == 0 {
		t.Fatalf("agent route did not respond over the injected listener")
	}

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	// Shutdown already closed ln; nothing more to release.
}

// TestRestartLifecycle is the load-bearing half (WO-150 acceptance): a full
// serve -> shutdown -> rebind cycle on the SAME socket path must leave no orphan.
// After Shutdown + unlink, a fresh Serve must rebind cleanly;
// if Shutdown leaked the socket, the second bind would fail with EADDRINUSE.
// WO-150: the same socket path serves again after shutdown
func TestRestartLifecycle(t *testing.T) {
	root := shortSocketRoot(t)
	sock := filepath.Join(root, "hb.sock")
	cfg := newConfig(t, root)

	for cycle := range 3 {
		ln := unixListener(t, sock)
		srv, err := embed.ServeLocal(context.Background(), ln, cfg)
		if err != nil {
			t.Fatalf("cycle %d ServeLocal: %v", cycle, err)
		}
		code, err := unixGet(t, sock, "/healthz")
		if err != nil || code != http.StatusOK {
			t.Fatalf("cycle %d healthz: code=%d err=%v", cycle, code, err)
		}
		// Shutdown drains AND closes the listener (net/http). The caller does not
		// re-Close it; it only unlinks the socket file before the next rebind.
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatalf("cycle %d Shutdown: %v", cycle, err)
		}
		if err := os.Remove(sock); err != nil && !os.IsNotExist(err) {
			t.Fatalf("cycle %d unlink: %v", cycle, err)
		}
	}
}

// WO-163: with a verify key, requests need a token
func TestServeLocalWithVerifyKeyRequiresAuth(t *testing.T) {
	root := shortSocketRoot(t)
	sock := filepath.Join(root, "hb.sock")
	verifyKey, signedKey := signedKeyFor(t, "operator")
	cfg := newConfig(t, root)
	cfg.AuthDisabled = false
	cfg.APIVerifyKey = verifyKey

	ln := unixListener(t, sock)
	srv, err := embed.ServeLocal(context.Background(), ln, cfg)
	if err != nil {
		t.Fatalf("ServeLocal: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		_ = os.Remove(sock)
	})

	code, err := unixGet(t, sock, "/v0/agents/sessions/missing/inbox")
	if err != nil {
		t.Fatalf("unauthenticated inbox request: %v", err)
	}
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated inbox status = %d, want 401", code)
	}

	code, err = unixGetWithAuth(t, sock, "/v0/agents/sessions/missing/inbox", signedKey)
	if err != nil {
		t.Fatalf("authenticated inbox request: %v", err)
	}
	if code != http.StatusNotFound {
		t.Fatalf("authenticated inbox status = %d, want 404 after auth passes", code)
	}
}

// WO-163: no open auth on a public listener
func TestServeLocalRejectsUnauthenticatedNonLocalListener(t *testing.T) {
	root := t.TempDir()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("Listen(tcp): %v", err)
	}
	defer func() { _ = ln.Close() }()

	if _, err := embed.ServeLocal(context.Background(), ln, newConfig(t, root)); err == nil {
		t.Fatalf("ServeLocal accepted AuthDisabled on non-local listener")
	}
}

// TestNoSplitBrainSecondBindFails proves the single-leader guard: while one
// embedded server holds the socket, a second bind on the same path FAILS rather
// than silently producing two leaders / two rosters. The embed package does not
// arbitrate leadership; the bound socket is the structural guard, and this test
// pins that the guard actually holds.
// WO-150: a held socket path refuses a second bind
func TestNoSplitBrainSecondBindFails(t *testing.T) {
	root := shortSocketRoot(t)
	sock := filepath.Join(root, "hb.sock")
	cfg := newConfig(t, root)

	ln := unixListener(t, sock)
	srv, err := embed.ServeLocal(context.Background(), ln, cfg)
	if err != nil {
		t.Fatalf("ServeLocal: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background()) // also closes ln
	})

	// Second bind on the SAME path must fail while the first holds it.
	if second, err := net.Listen("unix", sock); err == nil {
		_ = second.Close()
		t.Fatalf("second bind on %s succeeded; expected the held socket to reject a co-leader", sock)
	}
}

// TestServeRejectsBadConfig guards the required-dependency contract.
// WO-154: missing paths, auth or listener are refused
func TestServeRejectsBadConfig(t *testing.T) {
	root := shortSocketRoot(t)
	ln := unixListener(t, filepath.Join(root, "hb.sock"))
	t.Cleanup(func() { _ = ln.Close() })

	cases := map[string]embed.LocalConfig{
		"no store path":    {ArtifactRoot: filepath.Join(root, "artifacts")},
		"no artifact root": {StorePath: filepath.Join(root, "hivebus.db")},
		"no auth config": {
			StorePath:    filepath.Join(root, "hivebus.db"),
			ArtifactRoot: filepath.Join(root, "artifacts"),
		},
	}
	for name, cfg := range cases {
		if _, err := embed.ServeLocal(context.Background(), ln, cfg); err == nil {
			t.Fatalf("%s: ServeLocal accepted an invalid config", name)
		}
	}
	if _, err := embed.ServeLocal(context.Background(), nil, newConfig(t, root)); err == nil {
		t.Fatalf("nil listener: ServeLocal accepted a nil listener")
	}
}

// WO-156: Shutdown still returns after Err
func TestErrBeforeShutdownDoesNotConsumeTerminalState(t *testing.T) {
	root := shortSocketRoot(t)
	sock := filepath.Join(root, "hb.sock")
	ln := unixListener(t, sock)

	srv, err := embed.ServeLocal(context.Background(), ln, newConfig(t, root))
	if err != nil {
		t.Fatalf("ServeLocal: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("listener close: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := srv.Err(); err != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := srv.Err(); err == nil {
		t.Fatalf("Err() did not report the closed listener")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && ctx.Err() != nil {
		t.Fatalf("Shutdown after Err waited for context expiry: %v", err)
	}
}

// WO-407@v2: wait past the 250ms watch poll interval when proving no extra SSE event is emitted.
const embedWatchPollIdleWindow = 400 * time.Millisecond

// WO-407@v2: bound streaming watch requests across multi-page replays without truncating legitimate poll waits.
const embedWatchStreamTimeout = 10 * time.Second

// WO-407@v2: how long one test request may take
const embedRequestTimeout = 5 * time.Second

// WO-407@v2: a request context with a deadline, which covers the dial, the write and the wait for headers
func embedRequestContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), embedRequestTimeout)
	t.Cleanup(cancel)
	return ctx
}

// WO-407@v2: wire SSE event name emitted on post-200 watch errors so tests reject unexpected error frames.
const embedWatchEventError = "error"

// WO-407@v2: capture raw SSE frame fields and blank-line termination for embedded watch wire assertions.
type embedWatchFrame struct {
	id         string
	event      string
	data       string
	rawLines   []string
	terminated bool
}

// WO-407@v2: decode JSON watch event payloads over the public HTTP wire without importing internal packages.
type embedWatchEvent struct {
	Sequence   int64                        `json:"sequence"`
	ThreadID   string                       `json:"thread_id"`
	EventKind  string                       `json:"event_kind"`
	EventAt    time.Time                    `json:"event_at"`
	Thread     *embedWatchThreadPayload     `json:"thread,omitempty"`
	Transition *embedWatchTransitionPayload `json:"transition,omitempty"`
	Envelope   *embedWatchEnvelopePayload   `json:"envelope,omitempty"`
}

// WO-407@v2: decode thread.created payload fields returned on the embedded watch stream.
type embedWatchThreadPayload struct {
	ThreadID string `json:"thread_id"`
	Status   string `json:"status"`
}

// WO-407@v2: decode thread.transitioned payload fields returned on the embedded watch stream.
type embedWatchTransitionPayload struct {
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WO-407@v2: decode envelope payload fields returned on the embedded watch stream.
type embedWatchEnvelopePayload struct {
	MessageID string          `json:"message_id"`
	ThreadID  string          `json:"thread_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// WO-407@v2: pass asynchronously scanned SSE frames or scanner errors from a live watch reader goroutine.
type embedWatchFrameResult struct {
	frame embedWatchFrame
	err   error
}

// WO-407@v2: decode ordered partial-result chunk indices from task.result.partial envelope payloads.
type embedPartialChunk struct {
	Chunk int `json:"chunk"`
}

// WO-407@v2: start an embedded runtime over a caller-provided Unix socket listener and manage clean shutdown.
func startEmbeddedLocalServer(t *testing.T) (string, embed.LocalConfig) {
	t.Helper()

	root := shortSocketRoot(t)
	sock := filepath.Join(root, "hb.sock")
	ln := unixListener(t, sock)
	cfg := newConfig(t, root)

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srv, err := embed.ServeLocal(srvCtx, ln, cfg)
	if err != nil {
		srvCancel()
		_ = ln.Close()
		t.Fatalf("ServeLocal: %v", err)
	}

	t.Cleanup(func() {
		srvCancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		_ = os.Remove(sock)
	})

	return sock, cfg
}

// WO-407@v2: build an HTTP client over a Unix listener without a fixed client timeout so SSE streams use request contexts.
func newUnixHTTPClient(t *testing.T, socketPath string) *http.Client {
	t.Helper()

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)

	return &http.Client{Transport: transport}
}

// WO-407@v2: send a JSON POST request over the embedded Unix listener and assert the HTTP status code.
func postUnixJSON(t *testing.T, client *http.Client, route string, body any, wantStatus int) []byte {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("Marshal(%s) error = %v", route, err)
	}
	req, err := http.NewRequestWithContext(embedRequestContext(t), http.MethodPost, "http://unix"+route, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest(%s) error = %v", route, err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s error = %v", route, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll(%s) error = %v", route, err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("POST %s status = %d, want %d, body = %s", route, resp.StatusCode, wantStatus, string(respBody))
	}
	return respBody
}

// WO-407@v2: create a reported thread through the embedded HTTP API over the injected listener.
func mustCreateEmbedThread(t *testing.T, client *http.Client, threadID string, createdAt time.Time) {
	t.Helper()

	thread := map[string]any{
		"thread_id":     threadID,
		"title":         "Embedded watch replay verification",
		"status":        "reported",
		"customer_tier": "pro",
		"source":        "nullbot",
		"participants": []map[string]any{
			{
				"id":               "collector.nullbot",
				"participant_type": "service",
				"kind":             "collector",
				"display_name":     "Nullbot Collector",
				"visibility":       "thread",
				"service": map[string]any{
					"service_name": "nullbot",
				},
			},
		},
		"created_at": createdAt,
		"updated_at": createdAt,
	}
	postUnixJSON(t, client, "/v0/threads", thread, http.StatusCreated)
}

// WO-407@v2: construct a valid envelope payload for embedded HTTP thread and lease routes.
func sampleEmbedEnvelope(
	threadID string,
	messageID string,
	from string,
	to []string,
	messageType string,
	payload json.RawMessage,
	replyTo string,
	idempotencyKey string,
	correlationID string,
	sentAt time.Time,
) map[string]any {
	env := map[string]any{
		"message_id":      messageID,
		"thread_id":       threadID,
		"from":            from,
		"to":              to,
		"type":            messageType,
		"payload":         payload,
		"sent_at":         sentAt,
		"idempotency_key": idempotencyKey,
		"trace": map[string]any{
			"correlation_id": correlationID,
		},
		"security": map[string]any{
			"scheme": "ed25519",
			"nonce":  "nonce_" + messageID,
		},
	}
	if replyTo != "" {
		env["reply_to"] = replyTo
	}
	return env
}

// WO-407@v2: claim a task through the embedded HTTP API and return the granted lease identifier.
func mustClaimEmbedTask(
	t *testing.T,
	client *http.Client,
	threadID string,
	taskMessageID string,
	workerID string,
	correlationID string,
	acceptedAt time.Time,
) string {
	t.Helper()

	accepted := sampleEmbedEnvelope(
		threadID,
		"msg_accept_"+taskMessageID,
		workerID,
		[]string{"collector.nullbot"},
		"task.accepted",
		json.RawMessage(`{"status":"accepted"}`),
		taskMessageID,
		"idem_accept_"+taskMessageID,
		correlationID,
		acceptedAt,
	)
	respBody := postUnixJSON(t, client, "/v0/workers/claim", map[string]any{
		"worker_id":         workerID,
		"task_message_id":   taskMessageID,
		"accepted_envelope": accepted,
		"lease_seconds":     300,
	}, http.StatusAccepted)

	var claimResp struct {
		Lease struct {
			LeaseID string `json:"lease_id"`
		} `json:"lease"`
	}
	if err := json.Unmarshal(respBody, &claimResp); err != nil {
		t.Fatalf("Unmarshal(claim response) error = %v", err)
	}
	if claimResp.Lease.LeaseID == "" {
		t.Fatalf("claim response missing lease_id: %s", string(respBody))
	}
	return claimResp.Lease.LeaseID
}

// WO-407@v2: parse one SSE frame from an embedded watch HTTP response while preserving framing boundaries.
func readNextEmbedSSEFrame(scanner *bufio.Scanner) (embedWatchFrame, bool, error) {
	var frame embedWatchFrame
	var dataLines []string
	var sawField bool

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if sawField {
				frame.data = strings.Join(dataLines, "\n")
				frame.terminated = true
				return frame, true, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		sawField = true
		switch {
		case strings.HasPrefix(line, "id:"):
			frame.id = strings.TrimPrefix(strings.TrimPrefix(line, "id:"), " ")
		case strings.HasPrefix(line, "event:"):
			frame.event = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		default:
			frame.rawLines = append(frame.rawLines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return embedWatchFrame{}, false, err
	}
	if sawField {
		frame.data = strings.Join(dataLines, "\n")
		return frame, true, nil
	}
	return embedWatchFrame{}, false, nil
}

// WO-407@v2: open a live watch SSE stream over the embedded Unix listener and verify SSE response headers.
func openEmbedWatchStream(
	t *testing.T,
	ctx context.Context,
	client *http.Client,
	threadID string,
	lastEventID string,
) (*http.Response, <-chan embedWatchFrameResult) {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/v0/threads/"+threadID+"/watch", nil)
	if err != nil {
		t.Fatalf("NewRequest(watch) error = %v", err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /v0/threads/%s/watch error = %v", threadID, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("watch status = %d, want 200, body = %s", resp.StatusCode, string(body))
	}
	if gotCT := resp.Header.Get("Content-Type"); gotCT != "text/event-stream" {
		_ = resp.Body.Close()
		t.Fatalf("watch Content-Type = %q, want %q", gotCT, "text/event-stream")
	}

	ch := make(chan embedWatchFrameResult, 64)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for {
			frame, ok, scanErr := readNextEmbedSSEFrame(scanner)
			if scanErr != nil {
				ch <- embedWatchFrameResult{err: scanErr}
				return
			}
			if !ok {
				return
			}
			ch <- embedWatchFrameResult{frame: frame}
		}
	}()

	return resp, ch
}

// WO-407@v2: validate SSE wire framing and decode one embedded thread watch event.
func decodeEmbedWatchFrame(t *testing.T, frame embedWatchFrame) embedWatchEvent {
	t.Helper()

	if !frame.terminated {
		t.Fatalf("watch frame missing terminating blank line: %#v", frame)
	}
	if len(frame.rawLines) > 0 {
		t.Fatalf("watch frame contained unexpected unframed lines: %#v", frame.rawLines)
	}
	if frame.event == embedWatchEventError {
		t.Fatalf("unexpected SSE error frame on watch stream: %s", frame.data)
	}
	if frame.id == "" || frame.event == "" || frame.data == "" {
		t.Fatalf("incomplete SSE watch frame: %#v", frame)
	}

	var ev embedWatchEvent
	if err := json.Unmarshal([]byte(frame.data), &ev); err != nil {
		t.Fatalf("Unmarshal(watch frame data) error = %v, data = %s", err, frame.data)
	}
	if frame.id != strconv.FormatInt(ev.Sequence, 10) {
		t.Fatalf("SSE id = %q, want %d", frame.id, ev.Sequence)
	}
	if frame.event == "envelope.appended" {
		t.Fatalf("SSE event name must be envelope type, not stored kind %q", frame.event)
	}
	if ev.Envelope != nil {
		if frame.event != ev.Envelope.Type {
			t.Fatalf("SSE event = %q, want envelope type %q", frame.event, ev.Envelope.Type)
		}
	} else if frame.event != ev.EventKind {
		t.Fatalf("SSE event = %q, want event kind %q", frame.event, ev.EventKind)
	}

	return ev
}

// WO-407@v2: assert a live embedded watch stream emits no unexpected frame across an idle poll window.
func assertNoEmbedWatchFrameDuringIdle(t *testing.T, ch <-chan embedWatchFrameResult, phase string) {
	t.Helper()

	idle := time.NewTimer(embedWatchPollIdleWindow)
	defer idle.Stop()

	select {
	case res, ok := <-ch:
		if !ok {
			t.Fatalf("%s: watch stream closed unexpectedly during idle window", phase)
		}
		if res.err != nil {
			t.Fatalf("%s: unexpected watch read error during idle window: %v", phase, res.err)
		}
		t.Fatalf("%s: unexpected SSE frame during idle window: %#v", phase, res.frame)
	case <-idle.C:
	}
}

// WO-407@v2: read one expected frame from a live embedded watch stream within a bounded timeout.
func readEmbedWatchFrameTimeout(t *testing.T, ch <-chan embedWatchFrameResult, label string) (embedWatchFrame, embedWatchEvent) {
	t.Helper()

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()

	select {
	case res, ok := <-ch:
		if !ok {
			t.Fatalf("%s: watch stream closed before expected frame", label)
		}
		if res.err != nil {
			t.Fatalf("%s: watch stream read error = %v", label, res.err)
		}
		return res.frame, decodeEmbedWatchFrame(t, res.frame)
	case <-timer.C:
		t.Fatalf("%s: timed out waiting for watch frame", label)
		return embedWatchFrame{}, embedWatchEvent{}
	}
}

// WO-407@v2: collect an exact number of embedded watch events for a resume cursor and verify idle silence afterward.
func collectEmbedWatchEventsUntilIdle(
	t *testing.T,
	client *http.Client,
	threadID string,
	lastEventID string,
	wantCount int,
) []embedWatchEvent {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), embedWatchStreamTimeout)
	resp, ch := openEmbedWatchStream(t, ctx, client, threadID, lastEventID)
	defer func() { _ = resp.Body.Close() }()
	defer func() {
		cancel()
		for range ch {
		}
	}()

	events := make([]embedWatchEvent, 0, wantCount)
	for i := 0; i < wantCount; i++ {
		_, ev := readEmbedWatchFrameTimeout(t, ch, fmt.Sprintf("cursor=%q frame %d", lastEventID, i+1))
		events = append(events, ev)
	}

	assertNoEmbedWatchFrameDuringIdle(t, ch, fmt.Sprintf("cursor=%q idle check", lastEventID))
	return events
}

// WO-407@v2: collect all SSE frames until clean terminal close over the embedded Unix listener.
func collectEmbedWatchEventsUntilClose(
	t *testing.T,
	client *http.Client,
	threadID string,
	lastEventID string,
) ([]embedWatchFrame, []embedWatchEvent) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), embedWatchStreamTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/v0/threads/"+threadID+"/watch", nil)
	if err != nil {
		t.Fatalf("NewRequest(watch) error = %v", err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /v0/threads/%s/watch (Last-Event-ID=%q) error = %v", threadID, lastEventID, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("watch status = %d, want 200, body = %s", resp.StatusCode, string(body))
	}
	if gotCT := resp.Header.Get("Content-Type"); gotCT != "text/event-stream" {
		t.Fatalf("watch Content-Type = %q, want %q", gotCT, "text/event-stream")
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var frames []embedWatchFrame
	var events []embedWatchEvent
	for {
		frame, ok, scanErr := readNextEmbedSSEFrame(scanner)
		if scanErr != nil {
			t.Fatalf("readNextEmbedSSEFrame(Last-Event-ID=%q) error = %v", lastEventID, scanErr)
		}
		if !ok {
			break
		}
		ev := decodeEmbedWatchFrame(t, frame)
		frames = append(frames, frame)
		events = append(events, ev)
	}

	return frames, events
}

// WO-407@v2: assert an exact ordered sequence slice for embedded watch replay checks.
func assertEmbedWatchSequences(t *testing.T, events []embedWatchEvent, want []int64) {
	t.Helper()

	if len(events) != len(want) {
		got := make([]int64, len(events))
		for i, ev := range events {
			got[i] = ev.Sequence
		}
		t.Fatalf("watch sequences = %v, want %v", got, want)
	}
	for i := range want {
		if events[i].Sequence != want[i] {
			t.Fatalf("events[%d].Sequence = %d, want %d", i, events[i].Sequence, want[i])
		}
	}
}

// WO-407@v2: verify uncommitted and rolled-back transitions stay invisible through embed.ServeLocal while a later committed transition streams as seq 2.
func TestServeLocalWatchHidesUncommittedTransitionOnRollback(t *testing.T) {
	sock, cfg := startEmbeddedLocalServer(t)
	client := newUnixHTTPClient(t, sock)

	const threadID = "thr_embed_rollback"
	baseAt := time.Date(2026, 4, 15, 7, 0, 0, 0, time.UTC)
	mustCreateEmbedThread(t, client, threadID, baseAt)

	liveCtx, liveCancel := context.WithTimeout(t.Context(), embedWatchStreamTimeout)
	liveResp, liveCh := openEmbedWatchStream(t, liveCtx, client, threadID, "")
	defer func() { _ = liveResp.Body.Close() }()
	defer func() {
		liveCancel()
		for range liveCh {
		}
	}()

	firstFrame, firstEvent := readEmbedWatchFrameTimeout(t, liveCh, "initial thread.created")
	if firstFrame.id != "1" || firstFrame.event != "thread.created" {
		t.Fatalf("first live frame = %#v, want id=1 event=thread.created", firstFrame)
	}
	if firstEvent.Thread == nil || firstEvent.Thread.Status != "reported" {
		t.Fatalf("first live event thread = %#v, want status=reported", firstEvent.Thread)
	}

	rawDB, err := sql.Open("sqlite", cfg.StorePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	// Insert an uncommitted transition in a separate transaction and verify embedded watchers never observe it.
	tx, err := rawDB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx(uncommitted) error = %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	uncommittedAt := baseAt.Add(1 * time.Minute)
	uncommittedPayload, err := json.Marshal(embedWatchTransitionPayload{
		Status:    "collecting",
		UpdatedAt: uncommittedAt,
	})
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("Marshal(uncommitted transition) error = %v", err)
	}
	if _, err := tx.ExecContext(
		t.Context(),
		`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
		threadID,
		"thread.transitioned",
		uncommittedAt.Format(time.RFC3339Nano),
		uncommittedPayload,
	); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert uncommitted transition error = %v", err)
	}

	assertNoEmbedWatchFrameDuringIdle(t, liveCh, "during uncommitted transaction")
	duringZero := collectEmbedWatchEventsUntilIdle(t, client, threadID, "0", 1)
	assertEmbedWatchSequences(t, duringZero, []int64{1})
	duringOne := collectEmbedWatchEventsUntilIdle(t, client, threadID, "1", 0)
	assertEmbedWatchSequences(t, duringOne, []int64{})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx.Rollback() error = %v", err)
	}

	assertNoEmbedWatchFrameDuringIdle(t, liveCh, "after rollback")
	afterRollbackZero := collectEmbedWatchEventsUntilIdle(t, client, threadID, "0", 1)
	assertEmbedWatchSequences(t, afterRollbackZero, []int64{1})
	afterRollbackOne := collectEmbedWatchEventsUntilIdle(t, client, threadID, "1", 0)
	assertEmbedWatchSequences(t, afterRollbackOne, []int64{})

	// Commit a real transition and confirm the live embedded watcher receives it as sequence 2 and resume cursors match [1,2], [2], [].
	committedAt := baseAt.Add(2 * time.Minute)
	committedPayload, err := json.Marshal(embedWatchTransitionPayload{
		Status:    "collecting",
		UpdatedAt: committedAt,
	})
	if err != nil {
		t.Fatalf("Marshal(committed transition) error = %v", err)
	}
	commitTx, err := rawDB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx(committed) error = %v", err)
	}
	if _, err := commitTx.ExecContext(
		t.Context(),
		`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
		threadID,
		"thread.transitioned",
		committedAt.Format(time.RFC3339Nano),
		committedPayload,
	); err != nil {
		_ = commitTx.Rollback()
		t.Fatalf("insert committed transition error = %v", err)
	}
	if err := commitTx.Commit(); err != nil {
		t.Fatalf("commitTx.Commit() error = %v", err)
	}

	secondFrame, secondEvent := readEmbedWatchFrameTimeout(t, liveCh, "committed thread.transitioned")
	if secondFrame.id != "2" || secondFrame.event != "thread.transitioned" {
		t.Fatalf("second live frame = %#v, want id=2 event=thread.transitioned", secondFrame)
	}
	if secondEvent.Sequence != 2 || secondEvent.EventKind != "thread.transitioned" {
		t.Fatalf("second live event = %#v, want sequence=2 event_kind=thread.transitioned", secondEvent)
	}
	if secondEvent.Transition == nil || secondEvent.Transition.Status != "collecting" || !secondEvent.Transition.UpdatedAt.Equal(committedAt) {
		t.Fatalf("second live transition = %#v, want collecting at %v", secondEvent.Transition, committedAt)
	}

	fromZero := collectEmbedWatchEventsUntilIdle(t, client, threadID, "0", 2)
	assertEmbedWatchSequences(t, fromZero, []int64{1, 2})
	if fromZero[1].Transition == nil || fromZero[1].Transition.Status != "collecting" {
		t.Fatalf("fromZero[1].Transition = %#v, want collecting", fromZero[1].Transition)
	}

	fromOne := collectEmbedWatchEventsUntilIdle(t, client, threadID, "1", 1)
	assertEmbedWatchSequences(t, fromOne, []int64{2})
	if fromOne[0].Transition == nil || fromOne[0].Transition.Status != "collecting" {
		t.Fatalf("fromOne[0].Transition = %#v, want collecting", fromOne[0].Transition)
	}

	fromTwo := collectEmbedWatchEventsUntilIdle(t, client, threadID, "2", 0)
	assertEmbedWatchSequences(t, fromTwo, []int64{})
}

// WO-407@v2: verify multi-page replay over 128 events, ordered partial results, and no duplicate on resume through embed.ServeLocal.
func TestServeLocalWatchMultiPageReplayOver128AndOrderedPartialsNoDuplicateOnResume(t *testing.T) {
	sock, _ := startEmbeddedLocalServer(t)
	client := newUnixHTTPClient(t, sock)

	const (
		threadID     = "thr_embed_multipage"
		workerID     = "worker.embed"
		taskMsgID    = "msg_task_embed"
		corrID       = "corr_embed_multipage"
		partialCount = 130
	)
	baseAt := time.Date(2026, 4, 15, 7, 0, 0, 0, time.UTC)
	mustCreateEmbedThread(t, client, threadID, baseAt)

	task := sampleEmbedEnvelope(
		threadID,
		taskMsgID,
		"collector.nullbot",
		[]string{workerID},
		"task.request",
		json.RawMessage(`{"issue":"embedded multipage watch"}`),
		"",
		"idem_task_embed",
		corrID,
		baseAt.Add(1*time.Second),
	)
	postUnixJSON(t, client, "/v0/threads/"+threadID+"/messages", task, http.StatusAccepted)

	acceptedAt := baseAt.Add(2 * time.Second)
	leaseID := mustClaimEmbedTask(t, client, threadID, taskMsgID, workerID, corrID, acceptedAt)

	for i := 1; i <= partialCount; i++ {
		idx := strconv.Itoa(i)
		partial := sampleEmbedEnvelope(
			threadID,
			"msg_partial_"+idx,
			workerID,
			[]string{"collector.nullbot"},
			"task.result.partial",
			json.RawMessage(fmt.Sprintf(`{"chunk":%d}`, i)),
			taskMsgID,
			"idem_partial_"+idx,
			corrID,
			acceptedAt.Add(time.Duration(i)*time.Second),
		)
		postUnixJSON(t, client, "/v0/workers/leases/"+leaseID+"/partial", map[string]any{
			"worker_id":       workerID,
			"result_envelope": partial,
		}, http.StatusAccepted)
	}

	finalEnv := sampleEmbedEnvelope(
		threadID,
		"msg_final_embed",
		workerID,
		[]string{"collector.nullbot"},
		"task.result.final",
		json.RawMessage(`{"status":"done"}`),
		taskMsgID,
		"idem_final_embed",
		corrID,
		acceptedAt.Add(time.Duration(partialCount+1)*time.Second),
	)
	postUnixJSON(t, client, "/v0/workers/leases/"+leaseID+"/complete", map[string]any{
		"worker_id":       workerID,
		"result_envelope": finalEnv,
	}, http.StatusOK)

	// Layout: 1 thread.created, 2 task.request, 3 task.accepted, 4 worker.lease, 5..134 partials (130), 135 task.result.final.
	const wantTotal = 4 + partialCount + 1

	allFrames, allEvents := collectEmbedWatchEventsUntilClose(t, client, threadID, "")
	if len(allEvents) != wantTotal {
		t.Fatalf("full replay count = %d, want %d (> 128 page size)", len(allEvents), wantTotal)
	}

	seen := make(map[int64]bool, wantTotal)
	partIdx := 0
	for i, ev := range allEvents {
		wantSeq := int64(i + 1)
		if ev.Sequence != wantSeq {
			t.Fatalf("allEvents[%d].Sequence = %d, want %d", i, ev.Sequence, wantSeq)
		}
		if seen[ev.Sequence] {
			t.Fatalf("duplicate sequence %d in multi-page replay", ev.Sequence)
		}
		seen[ev.Sequence] = true

		switch wantSeq {
		case 1:
			if allFrames[i].event != "thread.created" || ev.EventKind != "thread.created" {
				t.Fatalf("seq 1 = frame %q kind %q, want thread.created", allFrames[i].event, ev.EventKind)
			}
		case 2:
			if allFrames[i].event != "task.request" || ev.Envelope == nil || ev.Envelope.MessageID != taskMsgID {
				t.Fatalf("seq 2 = frame %q ev %#v, want task.request %q", allFrames[i].event, ev, taskMsgID)
			}
		case 3:
			if allFrames[i].event != "task.accepted" || ev.Envelope == nil {
				t.Fatalf("seq 3 = frame %q ev %#v, want task.accepted", allFrames[i].event, ev)
			}
		case 4:
			if allFrames[i].event != "worker.lease" || ev.EventKind != "worker.lease" {
				t.Fatalf("seq 4 = frame %q kind %q, want worker.lease", allFrames[i].event, ev.EventKind)
			}
		case wantTotal:
			if allFrames[i].event != "task.result.final" || ev.Envelope == nil || ev.Envelope.MessageID != "msg_final_embed" {
				t.Fatalf("seq %d = frame %q ev %#v, want task.result.final", wantSeq, allFrames[i].event, ev)
			}
		default:
			partIdx++
			if allFrames[i].event != "task.result.partial" {
				t.Fatalf("seq %d SSE event = %q, want task.result.partial", wantSeq, allFrames[i].event)
			}
			wantMsgID := "msg_partial_" + strconv.Itoa(partIdx)
			if ev.Envelope == nil || ev.Envelope.MessageID != wantMsgID {
				t.Fatalf("partial %d message_id = %#v, want %q", partIdx, ev.Envelope, wantMsgID)
			}
			var chunk embedPartialChunk
			if err := json.Unmarshal(ev.Envelope.Payload, &chunk); err != nil {
				t.Fatalf("Unmarshal(partial %d payload) error = %v", partIdx, err)
			}
			if chunk.Chunk != partIdx {
				t.Fatalf("partial %d chunk = %d, want %d", partIdx, chunk.Chunk, partIdx)
			}
		}
	}
	if partIdx != partialCount {
		t.Fatalf("partial count = %d, want %d", partIdx, partialCount)
	}

	// Resume from cursor 1 (multi-page resumed replay > 128), cursor 60 (mid-first-page), and cursor 128 (exact page boundary).
	for _, cursor := range []int64{1, 60, 128} {
		resumedFrames, resumedEvents := collectEmbedWatchEventsUntilClose(t, client, threadID, strconv.FormatInt(cursor, 10))
		wantLen := wantTotal - int(cursor)
		if len(resumedEvents) != wantLen {
			t.Fatalf("resume(after=%d) count = %d, want %d", cursor, len(resumedEvents), wantLen)
		}
		resumedSeen := make(map[int64]bool, wantLen)
		for i, ev := range resumedEvents {
			wantSeq := cursor + int64(i+1)
			if ev.Sequence != wantSeq {
				t.Fatalf("resume(after=%d)[%d].Sequence = %d, want %d", cursor, i, ev.Sequence, wantSeq)
			}
			if resumedSeen[ev.Sequence] {
				t.Fatalf("duplicate sequence %d on resume(after=%d)", ev.Sequence, cursor)
			}
			resumedSeen[ev.Sequence] = true

			if wantSeq >= 5 && wantSeq <= 4+partialCount {
				wantPart := int(wantSeq - 4)
				if resumedFrames[i].event != "task.result.partial" {
					t.Fatalf("resume(after=%d) seq %d SSE event = %q, want task.result.partial", cursor, wantSeq, resumedFrames[i].event)
				}
				wantMsgID := "msg_partial_" + strconv.Itoa(wantPart)
				if ev.Envelope == nil || ev.Envelope.MessageID != wantMsgID {
					t.Fatalf("resume(after=%d) seq %d envelope = %#v, want %q", cursor, wantSeq, ev.Envelope, wantMsgID)
				}
				var chunk embedPartialChunk
				if err := json.Unmarshal(ev.Envelope.Payload, &chunk); err != nil {
					t.Fatalf("resume(after=%d) Unmarshal(chunk %d) error = %v", cursor, wantPart, err)
				}
				if chunk.Chunk != wantPart {
					t.Fatalf("resume(after=%d) seq %d chunk = %d, want %d", cursor, wantSeq, chunk.Chunk, wantPart)
				}
			}
		}
		lastIdx := len(resumedEvents) - 1
		if resumedFrames[lastIdx].event != "task.result.final" || resumedEvents[lastIdx].Envelope == nil || resumedEvents[lastIdx].Envelope.Type != "task.result.final" {
			t.Fatalf("resume(after=%d) last event = frame %q ev %#v, want task.result.final", cursor, resumedFrames[lastIdx].event, resumedEvents[lastIdx])
		}
	}
}

// WO-407@v2: verify live ordered partial results stream through embed.ServeLocal and reconnect resume emits no duplicates.
func TestServeLocalWatchLiveOrderedPartialsAndResumeWithoutDuplicates(t *testing.T) {
	sock, _ := startEmbeddedLocalServer(t)
	client := newUnixHTTPClient(t, sock)

	const (
		threadID  = "thr_embed_live_partials"
		workerID  = "worker.embed.live"
		taskMsgID = "msg_task_live"
		corrID    = "corr_embed_live"
	)
	baseAt := time.Date(2026, 4, 15, 8, 0, 0, 0, time.UTC)
	mustCreateEmbedThread(t, client, threadID, baseAt)

	task := sampleEmbedEnvelope(
		threadID,
		taskMsgID,
		"collector.nullbot",
		[]string{workerID},
		"task.request",
		json.RawMessage(`{"issue":"live partial ordering"}`),
		"",
		"idem_task_live",
		corrID,
		baseAt.Add(1*time.Second),
	)
	postUnixJSON(t, client, "/v0/threads/"+threadID+"/messages", task, http.StatusAccepted)

	acceptedAt := baseAt.Add(2 * time.Second)
	leaseID := mustClaimEmbedTask(t, client, threadID, taskMsgID, workerID, corrID, acceptedAt)

	liveCtx, liveCancel := context.WithTimeout(t.Context(), embedWatchStreamTimeout)
	liveResp, liveCh := openEmbedWatchStream(t, liveCtx, client, threadID, "")
	closedLive := false
	closeLive := func() {
		if closedLive {
			return
		}
		closedLive = true
		liveCancel()
		for range liveCh {
		}
		_ = liveResp.Body.Close()
	}
	defer closeLive()

	// Drain initial 4 events: thread.created, task.request, task.accepted, worker.lease.
	firstHalf := make([]embedWatchEvent, 0, 6)
	for seq := int64(1); seq <= 4; seq++ {
		_, ev := readEmbedWatchFrameTimeout(t, liveCh, fmt.Sprintf("initial seq %d", seq))
		firstHalf = append(firstHalf, ev)
	}
	assertEmbedWatchSequences(t, firstHalf, []int64{1, 2, 3, 4})

	// Stream two live partials in order and verify each arrives before disconnect.
	for i := 1; i <= 2; i++ {
		idx := strconv.Itoa(i)
		partial := sampleEmbedEnvelope(
			threadID,
			"msg_live_partial_"+idx,
			workerID,
			[]string{"collector.nullbot"},
			"task.result.partial",
			json.RawMessage(fmt.Sprintf(`{"chunk":%d}`, i)),
			taskMsgID,
			"idem_live_partial_"+idx,
			corrID,
			acceptedAt.Add(time.Duration(i)*time.Second),
		)
		postUnixJSON(t, client, "/v0/workers/leases/"+leaseID+"/partial", map[string]any{
			"worker_id":       workerID,
			"result_envelope": partial,
		}, http.StatusAccepted)

		frame, ev := readEmbedWatchFrameTimeout(t, liveCh, "live partial "+idx)
		if frame.event != "task.result.partial" {
			t.Fatalf("live partial %d SSE event = %q, want task.result.partial", i, frame.event)
		}
		if ev.Envelope == nil || ev.Envelope.MessageID != "msg_live_partial_"+idx {
			t.Fatalf("live partial %d envelope = %#v, want msg_live_partial_%s", i, ev.Envelope, idx)
		}
		var chunk embedPartialChunk
		if err := json.Unmarshal(ev.Envelope.Payload, &chunk); err != nil {
			t.Fatalf("Unmarshal(live partial %d) error = %v", i, err)
		}
		if chunk.Chunk != i {
			t.Fatalf("live partial %d chunk = %d, want %d", i, chunk.Chunk, i)
		}
		firstHalf = append(firstHalf, ev)
	}
	assertEmbedWatchSequences(t, firstHalf, []int64{1, 2, 3, 4, 5, 6})

	// Disconnect after sequence 6, append partial 3 and final result, then resume from cursor 6 with no duplicates.
	closeLive()

	partial3 := sampleEmbedEnvelope(
		threadID,
		"msg_live_partial_3",
		workerID,
		[]string{"collector.nullbot"},
		"task.result.partial",
		json.RawMessage(`{"chunk":3}`),
		taskMsgID,
		"idem_live_partial_3",
		corrID,
		acceptedAt.Add(3*time.Second),
	)
	postUnixJSON(t, client, "/v0/workers/leases/"+leaseID+"/partial", map[string]any{
		"worker_id":       workerID,
		"result_envelope": partial3,
	}, http.StatusAccepted)

	finalEnv := sampleEmbedEnvelope(
		threadID,
		"msg_live_final",
		workerID,
		[]string{"collector.nullbot"},
		"task.result.final",
		json.RawMessage(`{"status":"done"}`),
		taskMsgID,
		"idem_live_final",
		corrID,
		acceptedAt.Add(4*time.Second),
	)
	postUnixJSON(t, client, "/v0/workers/leases/"+leaseID+"/complete", map[string]any{
		"worker_id":       workerID,
		"result_envelope": finalEnv,
	}, http.StatusOK)

	resumedFrames, resumedEvents := collectEmbedWatchEventsUntilClose(t, client, threadID, "6")
	assertEmbedWatchSequences(t, resumedEvents, []int64{7, 8})
	if resumedFrames[0].event != "task.result.partial" || resumedEvents[0].Envelope == nil || resumedEvents[0].Envelope.MessageID != "msg_live_partial_3" {
		t.Fatalf("resumed[0] = frame %q ev %#v, want task.result.partial msg_live_partial_3", resumedFrames[0].event, resumedEvents[0])
	}
	var chunk3 embedPartialChunk
	if err := json.Unmarshal(resumedEvents[0].Envelope.Payload, &chunk3); err != nil {
		t.Fatalf("Unmarshal(resumed partial 3) error = %v", err)
	}
	if chunk3.Chunk != 3 {
		t.Fatalf("resumed partial 3 chunk = %d, want 3", chunk3.Chunk)
	}
	if resumedFrames[1].event != "task.result.final" || resumedEvents[1].Envelope == nil || resumedEvents[1].Envelope.MessageID != "msg_live_final" {
		t.Fatalf("resumed[1] = frame %q ev %#v, want task.result.final msg_live_final", resumedFrames[1].event, resumedEvents[1])
	}

	combined := append(append([]embedWatchEvent(nil), firstHalf...), resumedEvents...)
	assertEmbedWatchSequences(t, combined, []int64{1, 2, 3, 4, 5, 6, 7, 8})
}
