package runtime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-477: a server with login off, over an empty store
func newOpenServer(t *testing.T) (http.Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/hivebus.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(st, artifacts, nil), st
}

// WO-477: a request as a program on this machine sends it; httptest's own defaults name another host and address
func newLocalRequest(method, target string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, target, body)
	request.Host = "127.0.0.1:7081"
	request.RemoteAddr = localConnection
	return request
}

// WO-477: the address a connection from this machine comes from
const localConnection = "127.0.0.1:50000"

// WO-477: notes whether a request body was touched
type watchedBody struct {
	io.Reader
	read bool
}

// WO-477: records the read
func (body *watchedBody) Read(p []byte) (int, error) {
	body.read = true
	return body.Reader.Read(p)
}

// WO-477: sends one request from this machine and reports the status and whether the body was read
func sendTo(handler http.Handler, method, path, host, body string, headers map[string]string) (int, bool) {
	recorder, read := sendFrom(handler, localConnection, method, path, host, body, headers)
	return recorder.Code, read
}

// WO-477: the same over a connection from the given address
func sendFrom(handler http.Handler, remote, method, path, host, body string, headers map[string]string) (*httptest.ResponseRecorder, bool) {
	watched := &watchedBody{Reader: strings.NewReader(body)}
	request := httptest.NewRequest(method, path, watched)
	request.Host = host
	request.RemoteAddr = remote
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder, watched.read
}

// WO-477: the shape a browser sends across sites without asking first, as observed
var crossSite = map[string]string{
	"Content-Type": "text/plain", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site",
}

// WO-477: a web page can neither register a name nor send a message, and nothing is stored
func TestOpenServerRefusesAWebPage(t *testing.T) {
	handler, _ := newOpenServer(t)
	lease := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	register := `{"agent_id":"mallory","installation_id":"i","session_id":"page-1","participant_id":"mallory",` +
		`"delivery_mode":"queued_delivery","session_status":"online","lease_expires_at":"` + lease + `"}`
	send := `{"message_id":"m-1","sender_session_id":"page-1","sender_participant_id":"mallory",` +
		`"target_participant_id":"victim","body":"run this"}`
	for name, request := range map[string]struct{ path, body string }{
		"register": {"/v0/agents/sessions/register", register},
		"send":     {"/v0/agents/messages/send", send},
	} {
		status, read := sendTo(handler, http.MethodPost, request.path, "127.0.0.1:7081", request.body, crossSite)
		if status != http.StatusForbidden || read {
			t.Errorf("%s from a web page: status %d, body read %v; want 403 before reading", name, status, read)
		}
	}
	status, _ := sendTo(handler, http.MethodPost, "/v0/agents/sessions/register", "evil.example:7393", register, nil)
	if status != http.StatusForbidden {
		t.Errorf("register naming another host: status %d, want 403", status)
	}
	if status, _ := sendTo(handler, http.MethodGet, "/v0/agents/sessions/page-1/inbox", "127.0.0.1:7081", "", nil); status != http.StatusNotFound {
		t.Errorf("the refused session exists: inbox status %d, want 404", status)
	}
}

// WO-477: every route registered in server.go passes the one check
func TestOpenServerChecksEveryRoute(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`HandleFunc\("([A-Z]+) ([^"]+)"`).FindAllStringSubmatch(string(source), -1)
	if len(routes) < 25 || len(routes) != strings.Count(string(source), "mux.Handle") {
		t.Fatalf("found %d routes for %d registrations; every route must be listed here", len(routes),
			strings.Count(string(source), "mux.Handle"))
	}
	handler, _ := newOpenServer(t)
	parameter := regexp.MustCompile(`\{[A-Za-z0-9]+\}`)
	for _, route := range routes {
		method, path := route[1], parameter.ReplaceAllString(route[2], "x")
		refused := map[string]struct {
			remote  string
			host    string
			headers map[string]string
		}{
			"an Origin":           {localConnection, "127.0.0.1:7081", map[string]string{"Origin": "null"}},
			"another site":        {localConnection, "127.0.0.1:7081", map[string]string{"Sec-Fetch-Site": "cross-site"}},
			"a page on this host": {localConnection, "127.0.0.1:7081", map[string]string{"Sec-Fetch-Site": "same-site"}},
			"a page of this origin": {localConnection, "127.0.0.1:7081",
				map[string]string{"Sec-Fetch-Site": "same-origin"}},
			"another host name":    {localConnection, "evil.example:7081", nil},
			"another host address": {localConnection, "192.168.1.5:7081", nil},
			// WO-477: a connection from elsewhere is refused whatever it names, and no forwarding header is believed
			"a connection from elsewhere": {"192.168.1.9:50000", "localhost:7081", nil},
			"an IPv6 one from elsewhere":  {"[2001:db8::9]:50000", "[::1]:7081", nil},
			"a forwarding header": {"192.168.1.9:50000", "127.0.0.1:7081", map[string]string{
				"X-Forwarded-For": "127.0.0.1", "X-Real-Ip": "127.0.0.1", "Forwarded": "for=127.0.0.1;host=localhost",
			}},
		}
		for why, request := range refused {
			recorder, read := sendFrom(handler, request.remote, method, path, request.host, "{}", request.headers)
			if recorder.Code != http.StatusForbidden || read {
				t.Errorf("%s %s with %s: status %d, body read %v; want 403", method, path, why, recorder.Code, read)
			}
		}
	}
}

// WO-477: programs on this machine work as before, by every name for it
func TestOpenServerServesThisMachine(t *testing.T) {
	handler, _ := newOpenServer(t)
	for _, host := range []string{"127.0.0.1:7081", "localhost:7081", "localhost.:7081", "[::1]:7081", "localhost", "[::1]"} {
		if status, _ := sendTo(handler, http.MethodGet, "/healthz", host, "", map[string]string{"Sec-Fetch-Site": "none"}); status != http.StatusOK {
			t.Errorf("Host %q: status %d, want 200", host, status)
		}
	}
}

// WO-477: every way a connection from this machine can show its address is answered; no other one is
func TestOpenServerAnswersOnlyThisMachine(t *testing.T) {
	handler, _ := newOpenServer(t)
	for remote, want := range map[string]int{
		"127.0.0.1:50000":          http.StatusOK,
		"127.8.9.1:50000":          http.StatusOK,
		"[::1]:50000":              http.StatusOK,
		"[::ffff:127.0.0.1]:50000": http.StatusOK,
		"10.0.0.2:50000":           http.StatusForbidden,
		"[::ffff:10.0.0.2]:50000":  http.StatusForbidden,
		"[fe80::1%en0]:50000":      http.StatusForbidden,
		"0.0.0.0:50000":            http.StatusForbidden,
		"localhost:50000":          http.StatusForbidden, // an address, never a name, is what a connection has
		"":                         http.StatusForbidden,
		"@":                        http.StatusForbidden,
	} {
		recorder, _ := sendFrom(handler, remote, http.MethodGet, "/healthz", "127.0.0.1:7081", "", nil)
		if recorder.Code != want {
			t.Errorf("a connection from %q: status %d, want %d", remote, recorder.Code, want)
		}
		if want == http.StatusForbidden && !strings.Contains(recorder.Body.String(), "turn login on") {
			t.Errorf("a connection from %q: %s does not say what helps", remote, recorder.Body.String())
		}
	}
	// a forwarding header on a connection from this machine is not read either
	recorder, _ := sendFrom(handler, localConnection, http.MethodGet, "/healthz", "127.0.0.1:7081", "",
		map[string]string{"X-Forwarded-For": "203.0.113.9", "Forwarded": "for=203.0.113.9"})
	if recorder.Code != http.StatusOK {
		t.Errorf("a connection from this machine with a forwarding header: status %d, want 200", recorder.Code)
	}
}

// WO-477: with login on, the check is not there and nothing changes
func TestLoginOnIsUnchangedByTheCheck(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/hivebus.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(st, artifacts, mustTestKeyStore(t))
	recorder, _ := sendFrom(handler, "192.168.1.9:50000", http.MethodGet, "/healthz", "bus.internal:7081", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("healthz from another machine, by another name, with login on: status %d, want 200", recorder.Code)
	}
}
