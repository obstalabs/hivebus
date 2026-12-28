package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-481@v3: a slow read of an empty inbox is followed by the renewal that came due during it
func TestARenewalDueAfterAReadGoesOutWithAnEmptyInbox(t *testing.T) {
	transport := &countingTransport{}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runner := answerRunner{transport: transport, now: func() time.Time { return now }, logs: io.Discard,
		options:       answerOptions{agentID: "a", sessionID: "s", heartbeatInterval: time.Minute, leaseDuration: time.Hour},
		lastHeartbeat: now.Add(-2 * time.Minute)}
	if err := runner.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if transport.renewals != 1 || !strings.EqualFold(runner.lastHeartbeat.Format(time.RFC3339), now.Format(time.RFC3339)) {
		t.Errorf("renewals %d, last %v", transport.renewals, runner.lastHeartbeat)
	}
}

// WO-481@v3: counts renewals; the inbox is empty
type countingTransport struct{ renewals int }

// WO-481@v3: the test double of that transport
func (transport *countingTransport) RegisterSession(context.Context, model.AgentSessionPayload) error {
	return nil
}

// WO-481@v3: the test double of that transport
func (transport *countingTransport) HeartbeatSession(context.Context, model.AgentSessionPayload) error {
	transport.renewals++
	return nil
}

// WO-481@v3: the test double of that transport
func (transport *countingTransport) FetchInbox(context.Context, string) ([]answerAgentMessageRecord, error) {
	return nil, nil
}

// WO-481@v3: the test double of that transport
func (transport *countingTransport) SendAnswer(context.Context, answerSendAgentMessageRequest) error {
	return nil
}

// WO-481@v3: the test double of that transport
func (transport *countingTransport) DeliverMessage(context.Context, string, string) error { return nil }

// WO-95@v2: facts too long for an answer
type longFacts struct{}

// WO-95@v2: always more than an answer may hold
func (longFacts) ResolveRepoStatus(context.Context, repoStatusRequest) (repoStatusFacts, error) {
	return repoStatusFacts{Project: strings.Repeat("p", answerMaxPayloadBytes)}, nil
}

// WO-95@v2: facts over the size of an answer are refused, not retried
func TestFactsTooLongForAnAnswerAreRefused(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := answerRunner{resolver: longFacts{}, privateKey: private, publicKey: public, logs: io.Discard,
		now: time.Now, random: rand.Reader, options: answerOptions{agentID: "a", answerTTL: time.Minute}}
	query := model.Envelope{MessageID: "q", ThreadID: "t", From: "c", To: []string{"a"}, Type: model.MessageTypeQuery,
		Trace: model.Trace{CorrelationID: "c"}}
	answer, refused, err := runner.buildAnswer(context.Background(), query, askQueryPayload{QuestionType: "repo_status"})
	if err != nil || !refused || !strings.Contains(string(answer.Payload), answerRepoStatusUnavailable) {
		t.Errorf("err %v, refused %v, payload %.200s", err, refused, answer.Payload)
	}
}
