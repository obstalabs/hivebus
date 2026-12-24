package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/spf13/cobra"
)

const (
	faultServer = "http://hivebus.test"
	faultSender = "codex/hivebus"
	faultReader = "peer/hivebus"
)

// WO-440: points the boardroom commands at a real server, through wrap if given
func faultBus(t *testing.T, wrap func(askHTTPDoer) askHTTPDoer) askHTTPDoer {
	t.Helper()
	direct := handlerBackedClient(newRuntimeAskHandler(t))
	used := direct
	if wrap != nil {
		used = wrap(direct)
	}
	old := boardroomHTTPClient
	boardroomHTTPClient = used
	t.Cleanup(func() { boardroomHTTPClient = old })
	return direct
}

// WO-440: runs a client command against the test server and returns its output.
func runBoardroom(cmd *cobra.Command, args ...string) (string, error) {
	var out bytes.Buffer
	cmd.SetArgs(append([]string{"--server", faultServer}, args...))
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	return out.String(), err
}

// WO-440: sends one message from the test sender to the test reader.
func sayTo(t *testing.T, sessionID, messageID string) {
	t.Helper()
	// each test role's worker token is its participant ID; see newRuntimeAskHandler
	_, err := runBoardroom(newSayCommand(), "--from", faultSender, "--to", faultReader, "--session-id", sessionID,
		"--message-id", messageID, "--operator-token", "operator-secret", "--worker-token", faultSender, "hello")
	if err != nil {
		t.Fatalf("say %q: %v", messageID, err)
	}
}

// WO-440: an ID that needs escaping in a path is escaped once
func TestMessageIDIsEscapedOnce(t *testing.T) {
	client := faultBus(t, nil)
	registerRuntimeAskSession(t, client, faultServer, faultReader, "reader-1", faultReader)
	sayTo(t, "sender-1", "note one%")
	sayTo(t, "sender-1", "team/note")

	out, err := runBoardroom(newInboxCommand(), "--session-id", "reader-1", "--worker-token", faultReader, "--ack")
	var printed struct {
		Delivered []string `json:"delivered"`
	}
	if err != nil || json.Unmarshal([]byte(out), &printed) != nil || len(printed.Delivered) != 2 {
		t.Fatalf("inbox --ack = %v, %s", err, out)
	}
}

// WO-440: a delivery that fails does not hide the messages that were read
func TestFailedDeliveryStillPrints(t *testing.T) {
	delivers := 0
	client := faultBus(t, func(direct askHTTPDoer) askHTTPDoer {
		return doerFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/deliver") {
				if delivers++; delivers%2 == 0 {
					return nil, errors.New("connection lost")
				}
			}
			return direct.Do(r)
		})
	})
	registerRuntimeAskSession(t, client, faultServer, faultReader, "reader-1", faultReader)
	sayTo(t, "sender-1", "note-1")
	sayTo(t, "sender-1", "note-2")
	sayTo(t, "sender-1", "note-3")

	for name, cmd := range map[string]*cobra.Command{"inbox": newInboxCommand(), "listen": newListenCommand()} {
		delivers = 0
		out, err := runBoardroom(cmd, "--session-id", "reader-1", "--worker-token", faultReader, "--ack")
		var printed struct {
			Status    string            `json:"status"`
			Messages  []json.RawMessage `json:"messages"`
			Delivered []string          `json:"delivered"`
			Error     string            `json:"error"`
		}
		if err == nil {
			t.Fatalf("%s: the failed delivery was not reported", name)
		}
		if jsonErr := json.NewDecoder(strings.NewReader(out)).Decode(&printed); jsonErr != nil {
			t.Fatalf("%s printed %q: %v", name, out, jsonErr)
		}
		if printed.Status != "deliver_failed" || len(printed.Messages) == 0 || len(printed.Delivered) != 1 ||
			!strings.Contains(printed.Error, "connection lost") {
			t.Errorf("%s printed %s", name, out)
		}
	}
}

// WO-440: say, inbox and listen use a session that is there; registering it again would drop its answer key
func TestBoardroomKeepsALiveSession(t *testing.T) {
	client := faultBus(t, nil)
	registerRuntimeAskSession(t, client, faultServer, faultReader, "reader-1", faultReader)
	publicKey, _ := deterministicAskSigningKey(7)
	wantKey := answerPublicKeyString(publicKey)
	err := boardroomRequest(context.Background(), boardroomOptions{serverURL: faultServer}, http.MethodPost,
		"/v0/agents/sessions/register", faultSender, model.AgentSessionPayload{
			AgentID: faultSender, InstallationID: "local", SessionID: "answering", ParticipantID: faultSender,
			AnswerPublicKey: wantKey, DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
			LeaseExpiresAt: boardroomNow().Add(defaultBoardroomLease).UTC().Format("2006-01-02T15:04:05Z07:00"),
		}, nil)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	keptKey := func(after string) {
		t.Helper()
		var reply struct {
			Session struct {
				AnswerPublicKey string `json:"answer_public_key"`
			} `json:"session"`
		}
		err := boardroomRequest(context.Background(), boardroomOptions{serverURL: faultServer}, http.MethodGet,
			"/v0/agents/sessions/answering/inbox", faultSender, nil, &reply)
		if err != nil || reply.Session.AnswerPublicKey != wantKey {
			t.Errorf("after %s the answer key is %q, %v", after, reply.Session.AnswerPublicKey, err)
		}
	}

	sayTo(t, "answering", "note-1")
	keptKey("say")
	for name, cmd := range map[string]*cobra.Command{"inbox": newInboxCommand(), "listen": newListenCommand()} {
		args := []string{"--session-id", "answering", "--participant", faultSender, "--worker-token", faultSender}
		if name == "listen" {
			args = append(args, "--timeout", "0s")
		}
		if _, err := runBoardroom(cmd, args...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		keptKey(name)
	}

	// a session held by this participant is not taken for another
	_, err = runBoardroom(newInboxCommand(), "--session-id", "answering", "--participant", faultReader,
		"--worker-token", faultSender)
	if err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("inbox for another participant = %v", err)
	}
}

// WO-440: one query that fails does not hold back the ones behind it
func TestAnswerGoesOnPastAFailedQuery(t *testing.T) {
	answerPublicKey, answerPrivateKey := deterministicAskSigningKey(41)
	queryPublicKey, queryPrivateKey := deterministicAskSigningKey(42)
	first := answerRecordForQuery(t, signedAnswerTestQuery(t, "repo_status", queryPublicKey, queryPrivateKey))
	second := answerRecordForQuery(t, signedAnswerTestQuery(t, "direct", queryPublicKey, queryPrivateKey))
	first.Message.MessageID, second.Message.MessageID = "first", "second"
	transport := &fakeAnswerTransport{inbox: []answerAgentMessageRecord{first, second}}
	runner := fakeAnswerRunner(answerPublicKey, answerPrivateKey, &firstSendFails{fakeAnswerTransport: transport},
		&fakeRepoStatusResolver{})

	err := runner.pollOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "first") {
		t.Errorf("pollOnce() = %v, want the failed query named", err)
	}
	if len(transport.delivered) != 1 || transport.delivered[0] != "second" {
		t.Errorf("delivered = %v, want only the second", transport.delivered)
	}
}

type firstSendFails struct {
	*fakeAnswerTransport
	sends int
}

// WO-440: fails the first answer send only.
func (transport *firstSendFails) SendAnswer(ctx context.Context, request answerSendAgentMessageRequest) error {
	if transport.sends++; transport.sends == 1 {
		return errors.New("send refused")
	}
	return transport.fakeAnswerTransport.SendAnswer(ctx, request)
}
