package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-417: a client transport that hands requests straight to a handler.
type doerFunc func(*http.Request) (*http.Response, error)

// WO-417: lets a function stand in for the HTTP client.
func (f doerFunc) Do(request *http.Request) (*http.Response, error) { return f(request) }

// WO-417: answers a request from the handler without a socket.
func serveDirectly(handler http.Handler, request *http.Request) *http.Response {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Result()
}

// WO-417: ask names itself as participant and agent, with a worker token as without auth.
func TestAskRegistersItsOwnIDAsAgent(t *testing.T) {
	signedIn := askOptions{from: "me/asker", sessionID: "s1"}
	signedIn.workerToken = signedIn.from // a test one is spelled like its ID
	for name, options := range map[string]askOptions{
		"open server": {from: "me/asker", sessionID: "s1", insecure: true},
		"with bearer": signedIn,
	} {
		var sent model.AgentSessionPayload
		transport := askLiveTransport{
			baseURL:     "http://bus",
			workerToken: options.workerToken,
			client: doerFunc(func(request *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(request.Body).Decode(&sent); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}),
		}
		if err := transport.registerAskerSession(options); err != nil {
			t.Fatalf("%s: register: %v", name, err)
		}
		if sent.ParticipantID != "me/asker" || sent.AgentID != "me/asker" || sent.SessionID != "s1" {
			t.Errorf("%s: participant %q, agent %q, session %q", name, sent.ParticipantID, sent.AgentID, sent.SessionID)
		}
	}
}

// WO-417: a heartbeat answered 404 makes the answerer register again.
func TestAnswerRegistersAgainWhenItsSessionIsGone(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatalf("artifacts: %v", err)
	}
	handler := runtime.NewHandler(st, artifacts, nil)

	// The guard only bounds a failing run; a passing one ends on the second registration.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	registrations, replaced, gone := 0, false, false
	client := doerFunc(func(request *http.Request) (*http.Response, error) {
		register := strings.HasSuffix(request.URL.Path, "/sessions/register")
		var payload model.AgentSessionPayload
		if register {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				return nil, err
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
		}
		response := serveDirectly(handler, request)
		switch {
		case register:
			registrations++
			if payload.SessionID != "a1" || payload.ParticipantID != "me/agent" || response.StatusCode != http.StatusCreated {
				t.Errorf("registration %q for %q = %d", payload.SessionID, payload.ParticipantID, response.StatusCode)
			}
			if registrations == 2 {
				if !gone {
					t.Error("registered again before any heartbeat was refused")
				}
				cancel()
			}
		case strings.HasSuffix(request.URL.Path, "/sessions/heartbeat"):
			if response.StatusCode == http.StatusNotFound {
				gone = true
			}
			if response.StatusCode == http.StatusOK && !replaced {
				replaced = true
				// another session of the same participant replaces the answerer's
				other := httptest.NewRequest(http.MethodPost, "/v0/agents/sessions/register", strings.NewReader(
					`{"session_id":"other","participant_id":"me/agent","agent_id":"me/agent","installation_id":"local",`+
						`"delivery_mode":"queued_delivery","session_status":"online","lease_expires_at":"2126-01-01T00:00:00Z"}`))
				if answer := serveDirectly(handler, other); answer.StatusCode != http.StatusCreated {
					t.Errorf("replacing registration = %d", answer.StatusCode)
				}
			}
		}
		return response, nil
	})

	err = runAnswer(ctx, io.Discard, io.Discard, answerOptions{
		agentID: "me/agent", serverURL: "http://bus", sessionID: "a1", installationID: "local",
		project: "demo", repoPath: t.TempDir(), insecure: true,
		pollInterval: time.Hour, heartbeatInterval: time.Millisecond,
		leaseDuration: time.Hour, answerTTL: time.Hour,
	}, answerRuntimeDeps{client: client})
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if registrations < 2 {
		t.Errorf("registrations = %d, want the answerer to register again", registrations)
	}
}

// WO-417: with auth off, serve accepts only addresses other machines cannot reach.
func TestServeWithAuthOffListensOnlyLocally(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel() // serve returns as soon as it would start serving

	serve := func(listen string) error {
		dir := t.TempDir()
		return runServe(stopped, io.Discard, listen,
			filepath.Join(dir, "events.db"), filepath.Join(dir, "artifacts"), "", true)
	}
	for _, listen := range []string{"0.0.0.0:0", ":0"} {
		if err := serve(listen); err == nil || !strings.Contains(err.Error(), "auth-disabled") {
			t.Errorf("serve --auth-disabled --listen %s: %v, want a refusal", listen, err)
		}
	}
	// the port is taken, so only a check made before listening can answer with the refusal
	held, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = held.Close() }()
	if err := serve(held.Addr().String()); err == nil || !strings.Contains(err.Error(), "auth-disabled") {
		t.Errorf("taken public port: %v, want the refusal before any listen", err)
	}
	if err := serve("127.0.0.1:0"); err != nil {
		t.Errorf("loopback: %v", err)
	}
}
