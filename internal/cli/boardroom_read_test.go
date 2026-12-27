package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// WO-521@v1: a bus that gives these messages to every read and notes what is acknowledged. It never says that more
// wait, as a server older than this release does.
type readBus struct {
	*httptest.Server
	mu    sync.Mutex
	acked []string
}

// WO-521@v1: ackDelay is how long each acknowledgement takes
func newReadBus(t *testing.T, ackDelay time.Duration, messages ...map[string]any) *readBus {
	t.Helper()
	records := make([]map[string]any, len(messages))
	for i, message := range messages {
		records[i] = map[string]any{"message": message}
	}
	reply, err := json.Marshal(map[string]any{"status": "ok", "messages": records})
	if err != nil {
		t.Fatal(err)
	}
	bus := &readBus{}
	bus.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/inbox") {
			_, _ = w.Write(reply)
			return
		}
		time.Sleep(ackDelay)
		if r.Context().Err() != nil {
			return
		}
		bus.mu.Lock()
		defer bus.mu.Unlock()
		parts := strings.Split(r.URL.Path, "/")
		bus.acked = append(bus.acked, parts[len(parts)-2])
		_, _ = io.WriteString(w, `{"status":"delivered"}`)
	}))
	t.Cleanup(bus.Close)
	return bus
}

// WO-521@v1: what the bus was told is read
func (b *readBus) acknowledged() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.acked)
}

// WO-521@v1: one waiting message
func waitingMessage(id, body string) map[string]any {
	return map[string]any{"message_id": id, "sender_participant_id": "agent/a", "body": body}
}

// WO-521@v1: runs `inbox`, or `listen` that does not wait, against the bus
func readInbox(bus *readBus, command string, out io.Writer, extra ...string) error {
	cmd := newInboxCommand()
	args := []string{"--server", bus.URL, "--session-id", "s-1", "--insecure"}
	if command == "listen" {
		cmd = newListenCommand()
		args = append(args, "--timeout", "0s")
	}
	cmd.SetArgs(append(args, extra...))
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	return cmd.Execute()
}

// WO-521@v1: a message as it is printed
type printedRead struct {
	Status   string `json:"status"`
	Messages []struct {
		Message struct {
			MessageID       string `json:"message_id"`
			Body            string `json:"body"`
			BodyCut         bool   `json:"body_cut"`
			BodyBytes       int    `json:"body_bytes"`
			TargetAnswerKey string `json:"target_answer_public_key"`
		} `json:"message"`
	} `json:"messages"`
	Delivered   []string `json:"delivered"`
	MoreWaiting bool     `json:"more_waiting"`
	LeftOut     int      `json:"left_out"`
	Error       string   `json:"error"`
}

// WO-521@v1: decodes what a command printed
func decodeRead(t *testing.T, printed []byte) printedRead {
	t.Helper()
	var read printedRead
	if err := json.Unmarshal(printed, &read); err != nil {
		t.Fatalf("printed %.300q: %v", printed, err)
	}
	return read
}

var readCommands = []string{"inbox", "listen"}

// WO-521@v1: a message that alone prints over the limit of one read is shown cut, and says so
func TestReadCutsAMessageLargerThanOneRead(t *testing.T) {
	bodies := map[string]string{
		"control characters": strings.Repeat("\x01", 64<<10),
		"mixed characters":   strings.Repeat("é\u202e\x1b\"<", 6000),
		"plain text":         strings.Repeat("a", 64<<10),
	}
	for name, body := range bodies {
		bus := newReadBus(t, 0, waitingMessage("m1", body), waitingMessage("m2", "second"))
		for _, command := range readCommands {
			for _, ack := range []string{"--ack=false", "--ack"} {
				var out bytes.Buffer
				if err := readInbox(bus, command, &out, ack); err != nil {
					t.Fatalf("%s, %s %s: %v", name, command, ack, err)
				}
				if out.Len() > boardroomMaxReadBytes {
					t.Errorf("%s, %s %s: printed %d bytes, at most %d", name, command, ack, out.Len(), boardroomMaxReadBytes)
				}
				read := decodeRead(t, out.Bytes())
				if len(read.Messages) != 1 || !read.MoreWaiting {
					t.Errorf("%s, %s %s: %d messages, more_waiting %t; want the large one alone, more waiting", name,
						command, ack, len(read.Messages), read.MoreWaiting)
					continue
				}
				shown := read.Messages[0].Message
				if !shown.BodyCut || shown.BodyBytes != len(body) {
					t.Errorf("%s, %s %s: body_cut %t, body_bytes %d, want true and %d", name, command, ack, shown.BodyCut,
						shown.BodyBytes, len(body))
				}
				// most of the room is used, and the cut falls between characters
				if len(shown.Body) < 1000 || !utf8.ValidString(shown.Body) || !strings.HasPrefix(body, shown.Body) {
					t.Errorf("%s, %s %s: %d bytes of body, not the start of the message", name, command, ack, len(shown.Body))
				}
				if ack == "--ack" && !slices.Equal(read.Delivered, []string{"m1"}) {
					t.Errorf("%s, %s: delivered %v, want the message shown", name, command, read.Delivered)
				}
			}
		}
	}
}

// WO-521@v1: what fits is printed whole, and only the command says that it cut
func TestReadLeavesAMessageThatFitsWhole(t *testing.T) {
	message := waitingMessage("m1", strings.Repeat("a", 1000))
	message["body_cut"], message["body_bytes"] = true, 7 // a server's claim is not printed
	bus := newReadBus(t, 0, message)
	for _, command := range readCommands {
		var out bytes.Buffer
		if err := readInbox(bus, command, &out); err != nil {
			t.Fatal(err)
		}
		shown := decodeRead(t, out.Bytes()).Messages[0].Message
		if shown.BodyCut || shown.BodyBytes != 0 || len(shown.Body) != 1000 {
			t.Errorf("%s: body_cut %t, body_bytes %d, %d bytes of body", command, shown.BodyCut, shown.BodyBytes, len(shown.Body))
		}
	}
}

// WO-521@v1: an older server stores names and keys of any size; they do not take a read over its limit
func TestReadStaysWithinItsLimitWhateverAMessageHolds(t *testing.T) {
	longName := waitingMessage("m1", "hello")
	longName["sender_participant_id"] = strings.Repeat("a", 100_000)
	longKey := waitingMessage("m2", "hello")
	longKey["target_answer_public_key"] = strings.Repeat("A", 100_000)
	bus := newReadBus(t, 0, longName, longKey)
	for _, command := range readCommands {
		var out bytes.Buffer
		if err := readInbox(bus, command, &out); err != nil {
			t.Fatal(err)
		}
		if out.Len() > boardroomMaxReadBytes {
			t.Errorf("%s: printed %d bytes, at most %d", command, out.Len(), boardroomMaxReadBytes)
			continue
		}
		read := decodeRead(t, out.Bytes())
		if read.LeftOut != 1 || len(read.Messages) != 1 || read.Messages[0].Message.MessageID != "m2" ||
			read.Messages[0].Message.TargetAnswerKey != "" {
			t.Errorf("%s: left_out %d, printed %.300s", command, read.LeftOut, out.String())
		}
	}
}

// WO-521@v1: an output that fails
type brokenOutput struct{}

// WO-521@v1: nothing gets through
func (brokenOutput) Write([]byte) (int, error) { return 0, errors.New("the output is gone") }

// WO-521@v1: what could not be printed is not marked read
func TestReadAcknowledgesOnlyWhatItPrinted(t *testing.T) {
	for _, command := range readCommands {
		bus := newReadBus(t, 0, waitingMessage("m1", "first"), waitingMessage("m2", "second"))
		if err := readInbox(bus, command, brokenOutput{}, "--ack"); err == nil {
			t.Errorf("%s: no error from an output that fails", command)
		}
		if acked := bus.acknowledged(); len(acked) != 0 {
			t.Errorf("%s: acknowledged %v, which was never printed", command, acked)
		}

		var out bytes.Buffer
		if err := readInbox(bus, command, &out, "--ack"); err != nil {
			t.Fatal(err)
		}
		read := decodeRead(t, out.Bytes())
		if !slices.Equal(bus.acknowledged(), []string{"m1", "m2"}) || !slices.Equal(read.Delivered, []string{"m1", "m2"}) {
			t.Errorf("%s: acknowledged %v, printed delivered %v", command, bus.acknowledged(), read.Delivered)
		}
		// the object is written in two parts and reads as one, as before
		var whole any = &boardroomListenOutput{}
		if command == "inbox" {
			whole = &boardroomInboxOutput{}
		}
		if err := json.Unmarshal(out.Bytes(), whole); err != nil {
			t.Fatal(err)
		}
		again, err := encodeJSON(whole)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(again, out.Bytes()) {
			t.Errorf("%s: printed\n%s\nwant\n%s", command, out.Bytes(), again)
		}
	}
}

// WO-521@v1: the acknowledgements of one read share one time limit, so a slow server does not hold the command
func TestReadAcknowledgesWithinOneTimeLimit(t *testing.T) {
	limit, floor := clientRequestLimit, clientCallFloor
	t.Cleanup(func() { clientRequestLimit, clientCallFloor = limit, floor })
	clientRequestLimit, clientCallFloor = time.Second, 200*time.Millisecond

	var messages []map[string]any
	for i := range 20 {
		messages = append(messages, waitingMessage(fmt.Sprintf("m%02d", i), "hello"))
	}
	runs := map[string][]string{"inbox": nil, "listen": {"--timeout", "1s"}}
	for command, extra := range runs {
		bus := newReadBus(t, 150*time.Millisecond, messages...)
		var out bytes.Buffer
		if err := readInbox(bus, command, &out, extra...); err != nil {
			t.Fatalf("%s without --ack: %v", command, err) // the control: the read itself is quick
		}

		out.Reset()
		start := time.Now()
		err := readInbox(bus, command, &out, append(extra, "--ack")...)
		if took := time.Since(start); took > 2500*time.Millisecond {
			t.Errorf("%s: took %v for one time limit of 1s", command, took)
		}
		read := decodeRead(t, out.Bytes())
		if err == nil || read.Error == "" || len(read.Messages) != 20 || len(read.Delivered) >= 20 {
			t.Errorf("%s: err %v, %d messages, %d delivered; want every message and the acknowledgements cut short",
				command, err, len(read.Messages), len(read.Delivered))
		}
	}
}

// WO-521@v1: a server before this release does not say that more wait, so a full batch may have more behind it
func TestReadSaysThatMoreMayWaitBehindAFullBatch(t *testing.T) {
	var messages []map[string]any
	for i := range olderServerRead {
		messages = append(messages, waitingMessage(fmt.Sprintf("m%02d", i), "hello"))
	}
	for count, more := range map[int]bool{olderServerRead: true, olderServerRead - 1: false} {
		bus := newReadBus(t, 0, messages[:count]...)
		for _, command := range readCommands {
			for _, ack := range []string{"--ack=false", "--ack"} {
				var out bytes.Buffer
				if err := readInbox(bus, command, &out, ack); err != nil {
					t.Fatal(err)
				}
				read := decodeRead(t, out.Bytes())
				if len(read.Messages) != count || read.MoreWaiting != more {
					t.Errorf("%s %s, %d waiting: printed %d, more_waiting %t, want %t", command, ack, count,
						len(read.Messages), read.MoreWaiting, more)
				}
			}
		}
	}
}
