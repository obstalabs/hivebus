package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-429: a real server where every agent has its own token, spelled like its ID. The tests drive every poll.
type sharedBus struct {
	t       *testing.T
	handler http.Handler
	admin   runtime.TokenEntry
	logs    *strings.Builder
	// what ask wrote beside its result, and whether its deliveries fail
	warned     *strings.Builder
	noDelivery *bool
}

const agentX, agentY, agentZ = "agent/x", "agent/y", "agent/z"

// WO-429: a server with two participants and a token each.
func newSharedBus(t *testing.T) sharedBus {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var entries []runtime.TokenEntry
	for _, id := range []string{"op", agentX, agentY, agentZ} {
		entry := runtime.TokenEntry{ID: id, Role: runtime.RoleWorker}
		entry.KeyHash = runtime.HashToken(id)
		if id == "op" {
			entry.Role = runtime.RoleOperator
		}
		entries = append(entries, entry)
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := runtime.ParseKeyStore(data)
	if err != nil {
		t.Fatal(err)
	}
	return sharedBus{t: t, handler: runtime.NewHandler(st, artifacts, keys), admin: entries[0], logs: &strings.Builder{},
		warned: &strings.Builder{}, noDelivery: new(bool)}
}

// WO-429: a client that reaches the server without a socket.
func (b sharedBus) direct() doerFunc {
	return func(r *http.Request) (*http.Response, error) { return serveDirectly(b.handler, r), nil }
}

// answerer builds and registers what `hivebus answer` runs.
// WO-429: one answering process for an ID and a session.
func (b sharedBus) answerer(id, session string) *answerRunner {
	b.t.Helper()
	public, private, err := answerSigningKey("", rand.Reader)
	if err != nil {
		b.t.Fatal(err)
	}
	options := answerOptions{agentID: id, serverURL: "http://bus", sessionID: session, installationID: "local",
		project: "demo", repoPath: "../..", leaseDuration: time.Hour, answerTTL: time.Hour}
	transport := answerHTTPTransport{baseURL: "http://bus", client: b.direct()}
	transport.operatorToken = b.admin.ID
	transport.workerToken = options.agentID
	runner := &answerRunner{options: options, transport: transport, resolver: gitRepoStatusResolver{},
		privateKey: private, publicKey: public, random: rand.Reader, now: time.Now,
		logs: b.logs, answered: map[string]struct{}{}}
	if err := runner.register(context.Background()); err != nil {
		b.t.Fatal(err)
	}
	return runner
}

// WO-429: one poll of that answerer.
func (b sharedBus) poll(runner *answerRunner) {
	b.t.Helper()
	if err := runner.pollOnce(context.Background()); err != nil {
		b.t.Errorf("poll of %s: %v", runner.options.agentID, err)
	}
}

// ask runs one live ask; onWait is called once, when ask first looks for the reply after sending.
// WO-429: one live ask from a session to an answerer.
func (b sharedBus) ask(from, session string, to *answerRunner, onWait func()) (askExchange, error) {
	b.t.Helper()
	options := askOptions{from: from, to: to.options.agentID, questionType: "canonical_repo", repoPath: "../..",
		serverURL: "http://bus", sessionID: session,
		answerPublicKey: base64.StdEncoding.EncodeToString(to.publicKey)}
	options.operatorToken = b.admin.ID
	options.workerToken = options.from
	sent, waited := false, false
	client := doerFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/messages/send") {
			sent = true
		}
		if r.Method == http.MethodGet && sent && !waited {
			waited = true
			onWait()
		}
		if *b.noDelivery && strings.HasSuffix(r.URL.Path, "/deliver") {
			return nil, io.ErrUnexpectedEOF
		}
		return serveDirectly(b.handler, r), nil
	})
	transport := askLiveTransport{baseURL: "http://bus", client: client, now: time.Now,
		sleep: func(time.Duration) {}, trustLog: b.warned, registered: map[string]struct{}{}}
	transport.operatorToken = options.operatorToken
	transport.workerToken = options.workerToken
	return buildLiveAskExchange(options, "which checkout is canonical?", time.Now(), rand.Reader, transport)
}

// inbox reads a session's inbox as its own agent, the way `hivebus inbox` does.
// WO-429: what a session's inbox holds.
func (b sharedBus) inbox(id, session string) boardroomInboxResponse {
	b.t.Helper()
	old := boardroomHTTPClient
	boardroomHTTPClient = b.direct()
	defer func() { boardroomHTTPClient = old }()
	options := boardroomOptions{serverURL: "http://bus", sessionID: session, leaseDuration: time.Hour}
	options.workerToken = id
	response, _, err := boardroomFetchAndMaybeAck(context.Background(), options)
	if err != nil {
		b.t.Fatalf("inbox of %s: %v", id, err)
	}
	return response
}

// WO-429: what the server answers for a session's inbox.
func (b sharedBus) session(id, session string) map[string]any {
	b.t.Helper()
	request, err := http.NewRequest(http.MethodGet, "http://bus/v0/agents/sessions/"+session+"/inbox", nil)
	if err != nil {
		b.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+id)
	var view struct {
		Session map[string]any `json:"session"`
	}
	if err := json.NewDecoder(serveDirectly(b.handler, request).Body).Decode(&view); err != nil {
		b.t.Fatal(err)
	}
	for _, moving := range []string{"last_seen_at", "lease_expires_at", "updated_at"} {
		delete(view.Session, moving)
	}
	return view.Session
}

// WO-429: queues a plain message that is not a query.
func (b sharedBus) say(to, message, text string) {
	b.t.Helper()
	quoted, err := json.Marshal(text)
	if err != nil {
		b.t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, "http://bus/v0/agents/messages/send", strings.NewReader(fmt.Sprintf(
		`{"message_id":%q,"sender_session_id":"s","sender_participant_id":"op","target_participant_id":%q,"body":%s}`,
		message, to, quoted)))
	if err != nil {
		b.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+b.admin.ID)
	if response := serveDirectly(b.handler, request); response.StatusCode != http.StatusCreated {
		b.t.Fatalf("say = %d", response.StatusCode)
	}
}

// WO-429: one agent answers and asks under one ID, whichever of the two reads the reply first.
func TestAgentAnswersAndAsksUnderOneID(t *testing.T) {
	for _, order := range []string{"answerer polls first", "ask reads first"} {
		t.Run(order, func(t *testing.T) {
			b := newSharedBus(t)
			x, y := b.answerer(agentX, "x-answer"), b.answerer(agentY, "y-answer")
			before := b.session(agentX, "x-answer")
			if before["capabilities"] == nil || before["roles"] == nil || before["answer_public_key"] == nil {
				t.Fatalf("the answerer registered nothing to lose: %+v", before)
			}

			exchange, err := b.ask(agentX, "x-answer", y, func() {
				b.poll(y)
				if order == "answerer polls first" {
					b.poll(x)
				}
			})
			if err != nil || exchange.Answers != 1 {
				t.Fatalf("x asking y: answers %d, %v", exchange.Answers, err)
			}
			b.poll(x)
			if left := b.inbox(agentX, "x-answer").Messages; len(left) != 0 {
				t.Errorf("the reply ask took is still queued: %d", len(left))
			}

			z, err := b.ask(agentZ, "z-ask", x, func() { b.poll(x) })
			if err != nil || z.Answers != 1 {
				t.Fatalf("z asking x afterwards: answers %d, %v", z.Answers, err)
			}
			want, _ := json.Marshal(before)
			got, _ := json.Marshal(b.session(agentX, "x-answer"))
			if string(got) != string(want) {
				t.Errorf("the answerer's session changed:\n%s\nwas\n%s", got, want)
			}
		})
	}
}

// WO-429: a new session ID under the answerer's ID takes turns with it, and ask says so.
func TestAskSaysWhenAnotherSessionTookOver(t *testing.T) {
	b := newSharedBus(t)
	x, y := b.answerer(agentX, "x-answer"), b.answerer(agentY, "y-answer")
	_, err := b.ask(agentX, "x-other", y, func() {
		if err := x.heartbeat(context.Background()); err != nil {
			t.Errorf("heartbeat: %v", err)
		}
	})
	if err == nil || !strings.Contains(err.Error(), "took over") {
		t.Errorf("error = %v, want it to say another session took over", err)
	}
}

// WO-429: what is not a query is left for whoever reads it.
func TestAnswerLeavesOtherMessagesQueued(t *testing.T) {
	b := newSharedBus(t)
	x := b.answerer(agentX, "x-answer")
	b.say(agentX, "note-1", "hello from the boardroom")
	b.poll(x)
	b.poll(x)

	left := b.inbox(agentX, "x-answer").Messages
	if len(left) != 1 || left[0].Message.MessageID != "note-1" {
		t.Fatalf("inbox after the answerer = %+v, want the note", left)
	}
	if n := strings.Count(b.logs.String(), "message_id=note-1"); n != 1 {
		t.Errorf("logged %d times, want once: %s", n, b.logs.String())
	}
}

// WO-429: a full inbox of other messages can hide questions, and the answerer says so once.
func TestAnswerWarnsWhenUnreadMessagesFillTheInbox(t *testing.T) {
	const full = 32
	b := newSharedBus(t)
	x := b.answerer(agentX, "x-answer")
	warnings := func() int { return strings.Count(b.logs.String(), "may be hiding new questions") }
	for i := range full - 1 {
		b.say(agentX, fmt.Sprintf("note-%02d", i), "hello")
	}
	b.poll(x)
	if warnings() != 0 {
		t.Fatalf("warned below the limit")
	}
	b.say(agentX, "note-last", "hello")
	b.poll(x)
	b.poll(x)
	if warnings() != 1 {
		t.Errorf("warnings = %d, want one: %s", warnings(), b.logs.String())
	}
	if !strings.Contains(b.logs.String(), "--ack also marks replies ask has not read yet") {
		t.Errorf("the warning does not say what --ack takes: %s", b.logs.String())
	}

	b.ack(agentX, "x-answer", "note-last")
	b.poll(x)
	b.say(agentX, "note-again", "hello")
	b.poll(x)
	if warnings() != 2 {
		t.Errorf("warnings after the inbox cleared and filled again = %d, want 2", warnings())
	}
}

// WO-429: marks a message delivered.
func (b sharedBus) ack(id, session, message string) {
	b.t.Helper()
	transport := answerHTTPTransport{baseURL: "http://bus", client: b.direct()}
	transport.workerToken = id
	if err := transport.DeliverMessage(context.Background(), message, session); err != nil {
		b.t.Fatal(err)
	}
}

// WO-429: only the queued message that held the verified reply is taken: not a forged one before it,
// not a second copy after it.
func TestAskTakesOnlyTheReplyItVerified(t *testing.T) {
	b := newSharedBus(t)
	b.answerer(agentX, "x-answer")
	y := b.answerer(agentY, "y-answer")
	exchange, err := b.ask(agentX, "x-answer", y, func() {
		b.poll(y)
		queued := b.inbox(agentX, "x-answer").Messages[0].Message
		forged := strings.Replace(queued.Body, `"answered_by":"agent/y"`, `"answered_by":"agent/z"`, 1)
		if forged == queued.Body {
			t.Fatalf("nothing was changed in %s", queued.Body)
		}
		b.ack(agentX, "x-answer", queued.MessageID)
		b.say(agentX, "forged", forged)
		b.say(agentX, "real", queued.Body)
		b.say(agentX, "copy", queued.Body)
		b.say(agentX, "note", "not a reply at all")
	})
	if err != nil || exchange.Answers != 1 {
		t.Fatalf("answers %d, %v", exchange.Answers, err)
	}
	var left []string
	for _, record := range b.inbox(agentX, "x-answer").Messages {
		left = append(left, record.Message.MessageID)
	}
	if got := strings.Join(left, " "); got != "forged copy note" {
		t.Errorf("still queued: %q, want all but the real reply", got)
	}
}

// WO-429: ask marks a queued message only when its body is by itself the verified envelope.
func TestAskMarksOnlyABodyThatIsTheReply(t *testing.T) {
	for name, shape := range map[string]struct {
		body    string
		answers int
	}{
		"two envelopes in one body":   {`[%[1]s,%[1]s]`, 1},
		"a list of one":               {`[%[1]s]`, 1},
		"nested past what is decoded": {`{"envelope":%[1]s}`, 0},
		"an envelope with more in it": {`{"also":"this",%[2]s`, 1},
		"a field given twice":         {`{"message_id":"another",%[2]s`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSharedBus(t)
			b.answerer(agentX, "x-answer")
			y := b.answerer(agentY, "y-answer")
			exchange, err := b.ask(agentX, "x-answer", y, func() {
				b.poll(y)
				queued := b.inbox(agentX, "x-answer").Messages[0].Message
				b.ack(agentX, "x-answer", queued.MessageID)
				b.say(agentX, "wrapped", fmt.Sprintf(shape.body, queued.Body, queued.Body[1:]))
			})
			if err != nil || exchange.Answers != shape.answers {
				t.Fatalf("answers %d, %v, want %d", exchange.Answers, err, shape.answers)
			}
			if left := b.inbox(agentX, "x-answer").Messages; len(left) != 1 {
				t.Errorf("queued = %d, want the message kept", len(left))
			}
			if b.warned.Len() != 0 {
				t.Errorf("warned: %s", b.warned.String())
			}
		})
	}
}

// WO-429: white space does not make it another message.
func TestAskMarksTheReplyWhateverItsWhiteSpace(t *testing.T) {
	b := newSharedBus(t)
	b.answerer(agentX, "x-answer")
	y := b.answerer(agentY, "y-answer")
	exchange, err := b.ask(agentX, "x-answer", y, func() {
		b.poll(y)
		queued := b.inbox(agentX, "x-answer").Messages[0].Message
		b.ack(agentX, "x-answer", queued.MessageID)
		var spread bytes.Buffer
		if err := json.Indent(&spread, []byte(queued.Body), "", "    "); err != nil {
			t.Fatal(err)
		}
		b.say(agentX, "spread", spread.String())
	})
	if err != nil || exchange.Answers != 1 {
		t.Fatalf("answers %d, %v", exchange.Answers, err)
	}
	if left := b.inbox(agentX, "x-answer").Messages; len(left) != 0 {
		t.Errorf("queued = %d, want the reply taken", len(left))
	}
}

// WO-429: a verified answer is returned even when it cannot be marked, with a warning.
func TestAskWarnsWhenTheReplyCannotBeMarked(t *testing.T) {
	b := newSharedBus(t)
	b.answerer(agentX, "x-answer")
	y := b.answerer(agentY, "y-answer")
	*b.noDelivery = true
	exchange, err := b.ask(agentX, "x-answer", y, func() { b.poll(y) })
	if err != nil || exchange.Answers != 1 || !strings.Contains(b.warned.String(), "not marked delivered") {
		t.Errorf("answers %d, %v, warned %q", exchange.Answers, err, b.warned.String())
	}
}

// WO-429: only a missing session is registered; any other answer to the look is left alone.
func TestAskRegistersOnlyWhenItsSessionIsMissing(t *testing.T) {
	for name, look := range map[string]struct {
		status int
		body   string
	}{
		"another participant's": {http.StatusOK, `{"session":{"participant_id":"agent/y"}}`},
		"not readable":          {http.StatusOK, `<html>`},
		"refused":               {http.StatusForbidden, ``},
		"server error":          {http.StatusInternalServerError, ``},
	} {
		registered := false
		transport := askLiveTransport{baseURL: "http://bus", client: doerFunc(func(r *http.Request) (*http.Response, error) {
			registered = registered || r.Method == http.MethodPost
			return &http.Response{StatusCode: look.status, Body: io.NopCloser(strings.NewReader(look.body))}, nil
		})}
		err := transport.ensureAskerSession(askOptions{from: agentX, sessionID: "s", insecure: true})
		if err == nil || registered {
			t.Errorf("%s: err %v, registered %t", name, err, registered)
		}
	}
}

// WO-429: a poll that fails part way still remembers what it logged.
func TestAnswerLogsOnceAcrossFailedPolls(t *testing.T) {
	b := newSharedBus(t)
	x := b.answerer(agentX, "x-answer")
	b.say(agentX, "note-1", "hello")
	b.say(agentX, "bad-query", `{"type":"query"}`)
	b.say(agentX, "note-2", "after the query")
	transport := x.transport.(answerHTTPTransport)
	transport.client = doerFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/deliver") {
			return nil, io.ErrUnexpectedEOF
		}
		return serveDirectly(b.handler, r), nil
	})
	x.transport = transport
	for range 2 {
		if err := x.pollOnce(context.Background()); err == nil {
			t.Fatal("the poll did not fail")
		}
	}
	b.ack(agentX, "x-answer", "note-1")
	if err := x.pollOnce(context.Background()); err == nil || len(x.left) != 1 || !has(x.left, "note-2") {
		t.Errorf("a failed poll kept %d messages that are gone: %v", len(x.left), err)
	}
	for _, note := range []string{"note-1", "note-2"} {
		if n := strings.Count(b.logs.String(), "message_id="+note); n != 1 {
			t.Errorf("%s logged %d times, want once: %s", note, n, b.logs.String())
		}
	}
}

// WO-429: set membership.
func has(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}
