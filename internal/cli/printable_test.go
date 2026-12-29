package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/safetext"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-485@v1: what other parties wrote reaches the terminal and the log with nothing hidden in it: an escape code, a
// C1 control, a direction mark, zero-width and tag characters, a variation selector, a filler and a line break.
const otherText = "x\x1b[2J\u009b31m\u202e\u200b\U000E0061\U000E0101\u3164\ny"

// WO-485@v1: shownWhole reports whether printing s puts nothing hidden on the terminal, apart from its own line breaks and tabs
// when lines is set.
func shownWhole(s string, lines bool) bool {
	if lines {
		s = strings.NewReplacer("\n", "", "\t", "").Replace(s)
	}
	return safetext.Line(s) == s
}

// WO-485@v1: command errors show what the server sent
func TestCommandErrorsShowWhatTheServerSent(t *testing.T) {
	refuse := func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/watch") && r.URL.Query().Get("stream") == "" {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": otherText})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, otherText+"\x9b")
	}
	refusing := httptest.NewServer(http.HandlerFunc(refuse))
	t.Cleanup(refusing.Close)
	afterRegistering := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/register") {
			_, _ = io.WriteString(w, "{}")
			return
		}
		refuse(w, r)
	}))
	t.Cleanup(afterRegistering.Close)
	streaming := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		data, _ := json.Marshal(map[string]string{"error": otherText})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: "+string(data)+"\n\n")
	}))
	t.Cleanup(streaming.Close)

	for name, args := range map[string][]string{
		"say, registering": append([]string{"say"}, talkArgs(refusing.URL, "--from", "a", "--to", "b", "hi")...),
		"say, sending":     append([]string{"say"}, talkArgs(afterRegistering.URL, "--from", "a", "--to", "b", "hi")...),
		"inbox":            append([]string{"inbox"}, talkArgs(refusing.URL)...),
		"listen":           append([]string{"listen"}, talkArgs(refusing.URL, "--participant", "a")...),
		"ask, registering": append([]string{"ask"}, talkArgs(refusing.URL, "--to", "b", "--from", "a", "--type", "note")...),
		"ask, sending":     append([]string{"ask"}, talkArgs(afterRegistering.URL, "--to", "b", "--from", "a", "--type", "note")...),
		"watch":            {"watch", "thread", "--addr", refusing.URL},
		"watch, stream":    {"watch", "thread", "--addr", streaming.URL},
		"answer":           {"answer", "--agent", "a", "--server", refusing.URL, "--insecure"},
	} {
		err := endsWithin(t, context.Background(), 10*time.Second, NewRootCommand(), args...)
		switch {
		case err == nil:
			t.Errorf("%s: no error", name)
		case !shownWhole(err.Error(), false):
			t.Errorf("%s: %q reaches the terminal as it is", name, err.Error())
		case !strings.Contains(err.Error(), `\u001b`):
			t.Errorf("%s: %q does not show what the server sent", name, err.Error())
		}
	}
}

// WO-485@v1: Cobra's own messages keep their lines; an argument echoed in one does not act on the terminal.
func TestPrintErrorKeepsOurLines(t *testing.T) {
	command := NewRootCommand()
	command.SetArgs([]string{"sya"})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	unknown := command.Execute()
	command.SetArgs([]string{"say", "--\x1b[2J"})
	flag := command.Execute()
	var shown bytes.Buffer
	PrintError(&shown, unknown)
	PrintError(&shown, flag)
	if !strings.Contains(shown.String(), "Did you mean this?\n\tsay\n") || !strings.HasPrefix(shown.String(), "Error: ") {
		t.Errorf("the suggestion lost its lines: %q", shown.String())
	}
	if !shownWhole(shown.String(), true) {
		t.Errorf("%q reaches the terminal as it is", shown.String())
	}
}

// WO-485@v1: JSON output shows hidden characters
func TestJSONOutputShowsHiddenCharacters(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/hivebus.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bus := httptest.NewServer(runtime.NewHandler(st, artifacts, nil))
	t.Cleanup(bus.Close)

	run := func(args ...string) string {
		var out bytes.Buffer
		command := NewRootCommand()
		command.SetArgs(args)
		command.SetOut(&out)
		command.SetErr(io.Discard)
		if err := command.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !shownWhole(out.String(), true) {
			t.Errorf("%s prints hidden characters: %q", args[0], out.String())
		}
		return out.String()
	}
	reader := []string{"--server", bus.URL, "--insecure", "--session-id", "bs"}
	run(append([]string{"listen", "--participant", "b", "--timeout", "0s"}, reader...)...)
	run("say", "--server", bus.URL, "--insecure", "--session-id", "as", "--from", "a", "--to", "b", otherText)
	for _, command := range []string{"inbox", "listen"} {
		args := append([]string{command}, reader...)
		if command == "listen" {
			args = append(args, "--participant", "b", "--timeout", "0s")
		}
		var printed struct {
			Messages []struct {
				Message struct {
					Body string `json:"body"`
				} `json:"message"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(run(args...)), &printed); err != nil {
			t.Fatal(err)
		}
		if len(printed.Messages) != 1 || printed.Messages[0].Message.Body != otherText {
			t.Errorf("%s decodes to %q, want the body as sent", command, printed.Messages)
		}
	}
}

// WO-485@v1: watch prints events as JSON lines, and ask prints the exchange: both escape what others wrote.
func TestWatchAndAskOutputShowHiddenCharacters(t *testing.T) {
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		data, _ := json.Marshal(map[string]any{"sequence": 1, "thread_id": otherText, "event_kind": "note"})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+string(data)+"\n\n")
	}))
	t.Cleanup(stream.Close)
	var out bytes.Buffer
	watch := NewRootCommand()
	watch.SetArgs([]string{"watch", "thread", "--addr", stream.URL})
	watch.SetOut(&out)
	watch.SetErr(io.Discard)
	_ = watch.Execute() // the stream ends without a closing event
	if out.Len() == 0 || !shownWhole(out.String(), true) {
		t.Errorf("watch prints %q", out.String())
	}

	out.Reset()
	payload, err := json.Marshal(map[string]string{"answer": otherText})
	if err != nil {
		t.Fatal(err)
	}
	var exchange askExchange
	exchange.Answer.Payload = payload
	if err := writeAskJSON(&out, exchange); err != nil {
		t.Fatal(err)
	}
	if !shownWhole(out.String(), true) || !strings.Contains(out.String(), `\u001b`) {
		t.Errorf("ask prints %q", out.String())
	}
}

// WO-485@v1: One message gives at most one line of the answerer's log, and a value with spaces or marks is quoted.
func TestAnswerLogIsOneLinePerMessage(t *testing.T) {
	var logs bytes.Buffer
	runner := &answerRunner{
		options:   answerOptions{agentID: "a", sessionID: "s"},
		transport: answerHTTPTransport{baseURL: "http://127.0.0.1:1"}, // delivering fails; the line is written first
		logs:      &logs,
		answered:  map[string]struct{}{},
		now:       time.Now,
	}
	record := answerAgentMessageRecord{}
	record.Message.MessageID = "m-1 reason=answered\nanswered query_id=forged"
	body, err := json.Marshal(map[string]string{"type": "note", "message_id": "q " + otherText})
	if err != nil {
		t.Fatal(err)
	}
	record.Message.Body = string(body)
	_ = runner.handleMessage(context.Background(), record)
	got := logs.String()
	if strings.Count(got, "\n") != 1 || !shownWhole(got, true) || !strings.Contains(got, `message_id="m-1 reason=answered\n`) {
		t.Errorf("log = %q", got)
	}
	logs.Reset()
	runner.logf("answered query_id=%s question_type=%s answer_id=%s", "q-1", "repo_status\nfake line", "a-1")
	if got := logs.String(); got != "answered query_id=q-1 question_type=\"repo_status\\nfake line\" answer_id=a-1\n" {
		t.Errorf("log = %q", got)
	}
}
