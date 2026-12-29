package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// WO-492@v1: one read of the inbox prints at most 24 KiB, says when more waits, and acknowledges only what it printed.
// A message that alone is larger is printed by itself.

// readLimit is the stated number of bytes.
const readLimit = 24 << 10

// WO-492@v1: reader joins the bus as agent/reader with a writer beside it, and returns how to read and send there.
func reader(t *testing.T) (url string, read func(args ...string) (string, readOutput), send func(body string)) {
	t.Helper()
	url, login := talkingBus(t, false)
	for _, name := range []string{"reader", "writer"} {
		run(t, append([]string{"listen", "--server", url, "--session-id", name, "--participant", "agent/" + name,
			"--timeout", "0s"}, login...)...)
	}
	read = func(args ...string) (string, readOutput) {
		t.Helper()
		printed := run(t, append(append(args, "--server", url, "--session-id", "reader"), login...)...)
		var output readOutput
		if err := json.Unmarshal([]byte(printed), &output); err != nil {
			t.Fatalf("%v: %.300s", err, printed)
		}
		return printed, output
	}
	count := 0
	send = func(body string) {
		t.Helper()
		count++
		data, err := json.Marshal(map[string]any{
			"message_id": "hbm-" + strconv.Itoa(count), "sender_session_id": "writer",
			"sender_participant_id": "agent/writer", "target_participant_id": "agent/reader", "body": body,
		})
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.Post(url+"/v0/agents/messages/send", "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("send: %d", response.StatusCode)
		}
	}
	return url, read, send
}

// WO-492@v1: what a read prints, as far as these tests look
type readOutput struct {
	Messages []struct {
		Message struct {
			MessageID string `json:"message_id"`
			BodyCut   bool   `json:"body_cut"`
			BodyBytes int    `json:"body_bytes"`
		} `json:"message"`
	} `json:"messages"`
	Delivered   []string `json:"delivered"`
	MoreWaiting bool     `json:"more_waiting"`
}

// WO-492@v1: the IDs a read printed, in order
func (o readOutput) ids() []string {
	var ids []string
	for _, record := range o.Messages {
		ids = append(ids, record.Message.MessageID)
	}
	return ids
}

// WO-492@v1: one read prints at most the stated bytes
func TestOneReadPrintsAtMostTheStatedBytes(t *testing.T) {
	for name, test := range map[string]struct {
		command []string
		count   int
		body    string
	}{
		"inbox, long messages":  {[]string{"inbox"}, 10, strings.Repeat("a", 8000)},
		"listen, long messages": {[]string{"listen", "--timeout", "0s"}, 10, strings.Repeat("a", 8000)},
		"inbox, control codes":  {[]string{"inbox"}, 10, strings.Repeat("\x01", 2000)},
		"inbox, many short":     {[]string{"inbox"}, 40, "m"},
	} {
		t.Run(name, func(t *testing.T) {
			_, read, send := reader(t)
			var sent []string
			for i := range test.count {
				send(test.body)
				sent = append(sent, "hbm-"+strconv.Itoa(i+1))
			}
			first, again := read(test.command...)
			if !again.MoreWaiting {
				t.Errorf("control: without --ack, more waits: %.200s", first)
			}
			if _, repeated := read(test.command...); !slices.Equal(repeated.ids(), again.ids()) {
				t.Errorf("without --ack the same messages come again: %v then %v", again.ids(), repeated.ids())
			}
			var got []string
			for reads := 0; reads <= test.count; reads++ {
				printed, output := read(append(test.command, "--ack")...)
				if len(printed) > readLimit {
					t.Errorf("one read printed %d bytes", len(printed))
				}
				if !slices.Equal(output.ids(), output.Delivered) {
					t.Fatalf("printed %v, acknowledged %v", output.ids(), output.Delivered)
				}
				got = append(got, output.ids()...)
				if !output.MoreWaiting {
					break
				}
			}
			if !slices.Equal(got, sent) {
				t.Errorf("read %v, want each of the %d once", got, test.count)
			}
		})
	}
}

// WO-492@v1: a message larger than the read limit comes alone
// WO-521@v1: and cut to fit it
func TestAMessageLargerThanTheReadLimitComesAlone(t *testing.T) {
	_, read, send := reader(t)
	send(strings.Repeat("a", 40<<10))
	send("after it")
	printed, first := read("inbox", "--ack")
	if !slices.Equal(first.ids(), []string{"hbm-1"}) || !first.MoreWaiting || len(printed) > readLimit {
		t.Fatalf("first read: %v more=%v of %d bytes", first.ids(), first.MoreWaiting, len(printed))
	}
	if message := first.Messages[0].Message; !message.BodyCut || message.BodyBytes != 40<<10 {
		t.Errorf("first read: body_cut=%v body_bytes=%d", message.BodyCut, message.BodyBytes)
	}
	_, second := read("inbox", "--ack")
	if !slices.Equal(second.ids(), []string{"hbm-2"}) || second.MoreWaiting {
		t.Errorf("second read: %v more=%v", second.ids(), second.MoreWaiting)
	}
}

// WO-492@v1: What a server puts into an error must not push a read over its limit.
func TestAServersErrorTextStaysWithinTheReadLimit(t *testing.T) {
	long := strings.Repeat("\x01", 1<<20)
	failing := func(path string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, path):
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, long)
			case strings.HasSuffix(r.URL.Path, "/inbox"):
				body := strings.Repeat("a", 7000)
				_, _ = io.WriteString(w, `{"status":"ok","messages":[{"message":{"message_id":"hbm-1","body":"`+body+
					`"}},{"message":{"message_id":"hbm-2","body":"`+body+`"}}]}`)
			default:
				_, _ = io.WriteString(w, "{}")
			}
		}))
		t.Cleanup(server.Close)
		return server
	}
	for name, test := range map[string]struct {
		server *httptest.Server
		args   []string
	}{
		"acknowledgement, inbox":  {failing("/deliver"), []string{"inbox", "--ack"}},
		"acknowledgement, listen": {failing("/deliver"), []string{"listen", "--timeout", "0s", "--ack"}},
		"the read, listen":        {failing("/inbox"), []string{"listen", "--timeout", "0s"}},
	} {
		root := NewRootCommand()
		var out bytes.Buffer
		root.SetArgs(append(test.args, "--server", test.server.URL, "--session-id", "reader", "--insecure"))
		root.SetOut(&out)
		root.SetErr(io.Discard)
		err := root.ExecuteContext(context.Background())
		if err == nil || out.Len() == 0 {
			t.Errorf("%s: control: the command fails and still prints: %v", name, err)
		}
		if out.Len() > readLimit || len(err.Error()) > readLimit {
			t.Errorf("%s: printed %d bytes, error of %d", name, out.Len(), len(err.Error()))
		}
	}
}
