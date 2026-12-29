package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
)

// WO-153: counts requests, so a refused command is shown to have sent nothing
type countingDoer struct{ calls int }

// WO-153: records the call and fails it
func (doer *countingDoer) Do(*http.Request) (*http.Response, error) {
	doer.calls++
	return nil, errors.New("no request was expected")
}

// WO-153: the three commands with everything they need but a server
func boardroomCommands(server string) map[string]*cobra.Command {
	say := newSayCommand()
	say.SetArgs([]string{"--server", server, "--session-id", "s-1", "--from", "a", "--to", "b",
		"--operator-token", "t1", "--worker-token", "t2", "hello"})
	inbox := newInboxCommand()
	inbox.SetArgs([]string{"--server", server, "--session-id", "s-1", "--worker-token", "t2"})
	listen := newListenCommand()
	listen.SetArgs([]string{"--server", server, "--session-id", "s-1", "--worker-token", "t2", "--timeout", "0s"})
	commands := map[string]*cobra.Command{"say": say, "inbox": inbox, "listen": listen}
	for _, command := range commands {
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
	}
	return commands
}

// WO-153: tokens do not let the commands reach another machine
func TestBoardroomRefusesAServerOnAnotherMachine(t *testing.T) {
	servers := []string{
		"https://bus.example.com",
		"http://10.0.0.5:7081",
		"http://0.0.0.0:7081",
		"http://localhost.example.com:7081",
		"http://127.0.0.1@bus.example.com:7081",
		"http://127.1:7081",
		"http://[2001:db8::1]:7081",
	}
	for _, server := range servers {
		for name, command := range boardroomCommands(server) {
			doer := &countingDoer{}
			old := boardroomHTTPClient
			boardroomHTTPClient = doer
			err := command.Execute()
			boardroomHTTPClient = old
			if err == nil || !strings.Contains(err.Error(), "this machine") {
				t.Errorf("%s --server %s: error = %v, want a refusal naming this machine", name, server, err)
			}
			if doer.calls != 0 {
				t.Errorf("%s --server %s: sent %d requests, want 0", name, server, doer.calls)
			}
		}
	}
}

// WO-153: every spelling of this machine is accepted and reaches the server
func TestBoardroomAcceptsThisMachine(t *testing.T) {
	servers := []string{
		"http://localhost:7081", "http://localhost.:7081", "http://LocalHost:7081", "http://127.0.0.1:7081",
		"http://127.0.0.2:7081", "http://[::1]:7081",
	}
	for _, server := range servers {
		doer := &countingDoer{}
		old := boardroomHTTPClient
		boardroomHTTPClient = doer
		command := boardroomCommands(server)["inbox"]
		err := command.Execute()
		boardroomHTTPClient = old
		if doer.calls != 1 {
			t.Errorf("inbox --server %s: sent %d requests (%v), want 1", server, doer.calls, err)
		}
	}
}

// WO-153: a redirect from the bus is reported, never followed
func TestBoardroomFollowsNoRedirect(t *testing.T) {
	var followed atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer other.Close()
	bus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer bus.Close()

	for name, command := range boardroomCommands(bus.URL) {
		err := command.Execute()
		if err == nil || !strings.Contains(err.Error(), "307") {
			t.Errorf("%s: error = %v, want the redirect status", name, err)
		}
	}
	if got := followed.Load(); got != 0 {
		t.Fatalf("redirect followed %d times, want 0", got)
	}
}

// WO-153: a proxy is used only when it runs on this machine
func TestBoardroomUsesOnlyALocalProxy(t *testing.T) {
	request, err := http.NewRequest(http.MethodGet, "http://localhost.:7081/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	for proxy, used := range map[string]bool{
		"http://127.0.0.1:3128": true, "http://localhost:3128": true, "socks5://[::1]:1080": true,
		"http://proxy.example.com:8080": false, "http://10.0.0.9:3128": false,
	} {
		parsed, err := url.Parse(proxy)
		if err != nil {
			t.Fatal(err)
		}
		client := newBoardroomClient(func(*http.Request) (*url.URL, error) { return parsed, nil })
		got, err := baseTransport(client).Proxy(request)
		if err != nil || (got != nil) != used {
			t.Errorf("proxy %s: got %v, %v; want used = %v", proxy, got, err, used)
		}
	}
}

// WO-482@v1: baseTransport is the transport a client sends through, below the refusal of redirects.
func baseTransport(client *http.Client) *http.Transport {
	return client.Transport.(interface{ Unwrap() http.RoundTripper }).Unwrap().(*http.Transport)
}

// WO-153: the client itself refuses another machine, whatever called it
func TestBoardroomClientCannotLeaveThisMachine(t *testing.T) {
	client := newBoardroomClient(func(*http.Request) (*url.URL, error) { return url.Parse("http://127.0.0.1:3128") })
	transport := baseTransport(client)
	request, err := http.NewRequest(http.MethodGet, "http://bus.example.com/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.Proxy(request); !errors.Is(err, errBoardroomOtherMachine) {
		t.Errorf("request for another host through a local proxy: error = %v, want a refusal", err)
	}
	// 192.0.2.1 is reserved for documentation; the refusal comes before any connection is attempted.
	if _, err := transport.DialContext(context.Background(), "tcp", "192.0.2.1:80"); !errors.Is(err, errBoardroomOtherMachine) {
		t.Errorf("dial to another machine: error = %v, want a refusal", err)
	}
}
