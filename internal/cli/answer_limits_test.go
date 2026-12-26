package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-481@v1: reading a repository has a limit under the answerer's lease, a due heartbeat goes out before each
// message, and a repository that takes too long gets the fixed refusal while the next message is still handled.

// loopServer stands in for the bus and notes when the answerer's lease has run out.
type loopServer struct {
	now, leaseUntil time.Time
	lapses          []string
	inbox           []answerAgentMessageRecord
	answers         []answerSendAgentMessageRequest
}

// WO-481@v1: records a call made after the lease ran out
func (s *loopServer) seen(call string) {
	if s.now.After(s.leaseUntil) {
		s.lapses = append(s.lapses, fmt.Sprintf("%s %v after the lease ran out", call, s.now.Sub(s.leaseUntil)))
	}
}

// WO-481@v1: keeps the lease time the client asked for
func (s *loopServer) lease(payload model.AgentSessionPayload) error {
	until, err := time.Parse(time.RFC3339, payload.LeaseExpiresAt)
	s.leaseUntil = until
	return err
}

// WO-481@v1: the fake bus notes the lease at registration
func (s *loopServer) RegisterSession(_ context.Context, payload model.AgentSessionPayload) error {
	return s.lease(payload)
}

// WO-481@v1: and at each heartbeat
func (s *loopServer) HeartbeatSession(_ context.Context, payload model.AgentSessionPayload) error {
	s.seen("heartbeat")
	return s.lease(payload)
}

// WO-481@v1: the fake bus hands out the queued queries
func (s *loopServer) FetchInbox(context.Context, string) ([]answerAgentMessageRecord, error) {
	s.seen("inbox")
	return s.inbox, nil
}

// WO-481@v1: the fake bus keeps each answer
func (s *loopServer) SendAnswer(_ context.Context, request answerSendAgentMessageRequest) error {
	s.seen("answer")
	s.answers = append(s.answers, request)
	return nil
}

// WO-481@v1: the fake bus notes each delivery
func (s *loopServer) DeliverMessage(context.Context, string, string) error {
	s.seen("delivery")
	return nil
}

type resolverFunc func(context.Context, repoStatusRequest) (repoStatusFacts, error)

// WO-481@v1: a resolver made from a function
func (f resolverFunc) ResolveRepoStatus(ctx context.Context, request repoStatusRequest) (repoStatusFacts, error) {
	return f(ctx, request)
}

// WO-481@v1: an answer runner over the fake bus
func loopRunner(t *testing.T, server *loopServer, resolver repoStatusResolver, logs *bytes.Buffer) *answerRunner {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	runner := &answerRunner{
		options: answerOptions{
			agentID: "answerer", installationID: "test", sessionID: "answer-1", project: "p", repoPath: t.TempDir(),
			answerTTL: time.Minute, leaseDuration: defaultAnswerLeaseDuration,
			heartbeatInterval: defaultAnswerHeartbeatInterval,
		},
		transport: server, resolver: resolver, privateKey: privateKey, publicKey: publicKey,
		random: rand.Reader, now: func() time.Time { return server.now }, logs: logs,
		answered: map[string]struct{}{},
	}
	if err := runner.register(context.Background()); err != nil {
		t.Fatal(err)
	}
	return runner
}

// WO-481@v1: a signed query waiting in the inbox
func queuedQuery(t *testing.T, id string) answerAgentMessageRecord {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	query, err := buildSignedAskQuery(askOptions{from: "asker", to: "answerer", questionType: "repo_status"},
		"status?", time.Now().UTC(), privateKey, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	return answerAgentMessageRecord{Message: answerAgentMessage{MessageID: id, Body: string(body)}}
}

// WO-481@v1: answer keeps its lease through slow repositories
func TestAnswerKeepsItsLeaseThroughSlowRepositories(t *testing.T) {
	if answerRepositoryTimeLimit+defaultAnswerHeartbeatInterval >= defaultAnswerLeaseDuration {
		t.Fatalf("an answer may take %v and a heartbeat come %v before it; the lease is %v",
			answerRepositoryTimeLimit, defaultAnswerHeartbeatInterval, defaultAnswerLeaseDuration)
	}
	server := &loopServer{now: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}
	slow := resolverFunc(func(context.Context, repoStatusRequest) (repoStatusFacts, error) {
		server.now = server.now.Add(answerRepositoryTimeLimit)
		return repoStatusFacts{HeadFull: strings.Repeat("a", 40)}, nil
	})
	var logs bytes.Buffer
	runner := loopRunner(t, server, slow, &logs)

	server.now = server.now.Add(defaultAnswerHeartbeatInterval - time.Second) // a heartbeat not quite due
	server.inbox = []answerAgentMessageRecord{queuedQuery(t, "m1"), queuedQuery(t, "m2")}
	if err := runner.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(server.answers) != 2 || len(server.lapses) != 0 {
		t.Fatalf("%d answers, lapses: %v", len(server.answers), server.lapses)
	}
}

// WO-481@v1: answer refuses a repository that takes too long
func TestAnswerRefusesARepositoryThatTakesTooLong(t *testing.T) {
	const limit = 50 * time.Millisecond
	calls := 0
	resolver := gitRepoStatusResolver{
		timeLimit: limit,
		runGit: func(_ context.Context, _ string, args ...string) (string, error) {
			return strings.Repeat("a", 40), nil
		},
		dirty: func(ctx context.Context, _ string) (bool, error) {
			if calls++; calls > 1 {
				return false, nil
			}
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(5 * time.Second):
				return false, errors.New("nothing limited the call")
			}
		},
	}
	server := &loopServer{now: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}
	var logs bytes.Buffer
	runner := loopRunner(t, server, resolver, &logs)
	server.inbox = []answerAgentMessageRecord{queuedQuery(t, "m1"), queuedQuery(t, "m2")}
	if err := runner.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(server.answers) != 2 {
		t.Fatalf("%d answers, want 2; log:\n%s", len(server.answers), logs.String())
	}
	for i, want := range []bool{true, false} {
		var answer model.Envelope
		if err := json.Unmarshal([]byte(server.answers[i].Body), &answer); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(answer.Payload), answerRepoStatusUnavailable); got != want {
			t.Errorf("answer %d refused = %v, want %v: %s", i+1, got, want, answer.Payload)
		}
	}
	if !strings.Contains(logs.String(), "not read within 50ms") {
		t.Errorf("the log does not say why:\n%s", logs.String())
	}
}

// WO-481@v2: the time an answer lives counts from when it is sent, however long the repository took
func TestAnswerLivesFromWhenItIsSent(t *testing.T) {
	server := &loopServer{now: time.Now().UTC().Truncate(time.Second)}
	runner := loopRunner(t, server, resolverFunc(func(context.Context, repoStatusRequest) (repoStatusFacts, error) {
		server.now = server.now.Add(80 * time.Second) // longer than the answer lives
		return repoStatusFacts{}, nil
	}), &bytes.Buffer{})
	server.inbox = []answerAgentMessageRecord{queuedQuery(t, "m1")}
	if err := runner.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(server.answers) != 1 {
		t.Fatalf("answers = %d, want one", len(server.answers))
	}
	var answer model.Envelope
	if err := json.Unmarshal([]byte(server.answers[0].Body), &answer); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(answer.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if want := server.now.Add(time.Minute); answer.Deadline == nil || !answer.Deadline.Equal(want) || !payload.ExpiresAt.Equal(want) {
		t.Errorf("deadline %v, expires_at %v; want %v", answer.Deadline, payload.ExpiresAt, want)
	}
}

// WO-481@v2: a bus that takes its time over a renewal
type slowRenewal struct{ *loopServer }

// WO-481@v2: ten seconds pass while the heartbeat is under way
func (s slowRenewal) HeartbeatSession(ctx context.Context, payload model.AgentSessionPayload) error {
	err := s.loopServer.HeartbeatSession(ctx, payload)
	s.now = s.now.Add(10 * time.Second)
	return err
}

// WO-481@v2: the next heartbeat counts from before the last one was asked for
func TestAnswerCountsARenewalFromItsRequest(t *testing.T) {
	server := &loopServer{now: time.Now().UTC().Truncate(time.Second)}
	runner := loopRunner(t, server, resolverFunc(nil), &bytes.Buffer{})
	runner.transport = slowRenewal{server}
	asked := server.now
	if err := runner.heartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !runner.lastHeartbeat.Equal(asked) {
		t.Errorf("last heartbeat = %v, want when it was asked for, %v", runner.lastHeartbeat, asked)
	}
}

// WO-481@v2: a read that outlasts the wait of a default `ask` is logged, and a quick one is not
func TestAnswerSaysWhenAReadOutlastsADefaultAsk(t *testing.T) {
	for took, want := range map[time.Duration]bool{defaultAskLiveTimeout + time.Second: true, time.Second: false} {
		server := &loopServer{now: time.Now().UTC().Truncate(time.Second)}
		logs := &bytes.Buffer{}
		runner := loopRunner(t, server, resolverFunc(func(context.Context, repoStatusRequest) (repoStatusFacts, error) {
			server.now = server.now.Add(took)
			return repoStatusFacts{}, nil
		}), logs)
		server.inbox = []answerAgentMessageRecord{queuedQuery(t, "m1")}
		if err := runner.pollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(logs.String(), "--timeout"); got != want {
			t.Errorf("a read of %v: logged = %v, want %v:\n%s", took, got, want, logs)
		}
	}
}
