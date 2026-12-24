package runtime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/runtime/router"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-413@v2: asks the built handler, not the source: every operator route and every row of the worker table
// refuses a request without a token, operator routes refuse a worker token, and health is open.
func TestBuiltHandlerGuardsEveryRoute(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	asWorker := t.Name() + "/w" // derived, not a stored credential
	keys := testKeys(t, TokenEntry{ID: "worker-a", KeyHash: HashToken(asWorker), Role: RoleWorker})
	handler, ok := NewHandler(st, nil, keys).(*router.Router)
	if !ok {
		t.Fatal("NewHandler no longer returns the router")
	}
	status := func(pattern, bearer string) int {
		method, path := splitRoutePattern(t, pattern)
		request := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}

	operator := handler.OperatorRoutes()
	if len(operator) == 0 {
		t.Fatal("the router lists no operator route")
	}
	for _, pattern := range operator {
		t.Run(pattern, func(t *testing.T) {
			if code := status(pattern, ""); code != http.StatusUnauthorized {
				t.Errorf("without a token = %d, want %d", code, http.StatusUnauthorized)
			}
			if code := status(pattern, asWorker); code != http.StatusForbidden {
				t.Errorf("with a worker token = %d, want %d", code, http.StatusForbidden)
			}
		})
	}
	routes := (&server{}).workerRoutes()
	if len(routes) != 12 {
		t.Fatalf("worker routes = %d, want 12; a new route needs its checks and their tests", len(routes))
	}
	for _, route := range routes {
		t.Run(route.Pattern, func(t *testing.T) {
			if code := status(route.Pattern, ""); code != http.StatusUnauthorized {
				t.Errorf("without a token = %d, want %d", code, http.StatusUnauthorized)
			}
		})
	}
	if code := status("GET /healthz", ""); code != http.StatusOK {
		t.Errorf("health without a token = %d, want open", code)
	}
}

// WO-413@v2: a key store holding the given entries.
func testKeys(t *testing.T, entries ...TokenEntry) *KeyStore {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal tokens: %v", err)
	}
	keys, err := ParseKeyStore(data)
	if err != nil {
		t.Fatalf("parse tokens: %v", err)
	}
	return keys
}

// WO-413@v2: turns "POST /a/{id}" into a method and a concrete path.
func splitRoutePattern(t *testing.T, pattern string) (string, string) {
	t.Helper()
	method, path, found := strings.Cut(pattern, " ")
	if !found {
		t.Fatalf("route pattern %q has no method", pattern)
	}
	return method, placeholder.ReplaceAllString(path, "x")
}

// WO-413@v2: the path parameters of a route pattern.
var placeholder = regexp.MustCompile(`\{[^}]+\}`)

// WO-413@v2: each route keeps exactly the checks it needs; dropping one of several is caught here.
func TestEachWorkerRouteKeepsItsChecks(t *testing.T) {
	want := map[string][]workerCheck{
		"POST /v0/agents/sessions/register":                        {checkParticipantName, checkSessionOwner},
		"POST /v0/agents/sessions/heartbeat":                       {checkParticipantName, checkSessionOwner},
		"GET /v0/agents/sessions/{sessionID}/inbox":                {checkSessionOwner, checkChannelEntry},
		"POST /v0/agents/messages/{messageID}/deliver":             {checkSessionOwner, checkMessageRecipient, checkChannelEntry},
		"GET /v0/artifacts/{sha256}":                               {checkTaskFiles},
		"POST /v0/threads/{threadID}/artifacts":                    {checkTaskFiles},
		"POST /v0/workers/poll":                                    {checkParticipantName, checkTaskEligibility},
		"POST /v0/workers/claim":                                   {checkParticipantName, checkTaskEligibility},
		"POST /v0/workers/leases/{leaseID}/clarifications/request": {checkParticipantName, checkLeaseOwner},
		"POST /v0/workers/leases/{leaseID}/renew":                  {checkParticipantName, checkLeaseOwner},
		"POST /v0/workers/leases/{leaseID}/partial":                {checkParticipantName, checkLeaseOwner},
		"POST /v0/workers/leases/{leaseID}/complete":               {checkParticipantName, checkLeaseOwner},
	}

	got := map[string][]workerCheck{}
	for _, route := range (&server{}).workerRoutes() {
		got[route.Pattern] = route.Checks
	}
	if len(got) != len(want) {
		t.Errorf("worker routes = %d, want %d", len(got), len(want))
	}
	for pattern, checks := range want {
		for _, check := range checks {
			t.Run(pattern+" "+string(check), func(t *testing.T) {
				if !slices.Contains(got[pattern], check) {
					t.Errorf("%s no longer names %s", pattern, check)
				}
			})
		}
		if len(got[pattern]) != len(checks) {
			t.Errorf("%s checks = %v, want %v", pattern, got[pattern], checks)
		}
	}
}

// WO-413@v2: the real key store and router hands each handler the caller of the token that was presented.
func TestRegisteredRoutesPassTheTokensCaller(t *testing.T) {
	asWorker, asOperator := t.Name()+"/w", t.Name()+"/o" // derived, not stored credentials
	keys := testKeys(t,
		TokenEntry{ID: "worker-a", KeyHash: HashToken(asWorker), Role: RoleWorker},
		TokenEntry{ID: "op", KeyHash: HashToken(asOperator), Role: RoleOperator})

	for name, tc := range map[string]struct {
		keys   *KeyStore
		bearer string
		want   store.Caller
	}{
		"worker":        {keys, asWorker, store.WorkerCaller("worker-a")},
		"operator":      {keys, asOperator, store.OperatorCaller()},
		"auth disabled": {nil, "", store.LocalCaller()},
	} {
		var got store.Caller
		api := newRouter(tc.keys)
		api.Worker([]workerRoute{{
			Pattern: "POST /probe",
			Handle:  func(_ http.ResponseWriter, _ *http.Request, caller store.Caller) { got = caller },
			Checks:  []workerCheck{checkParticipantName},
		}})
		request := httptest.NewRequest(http.MethodPost, "/probe", nil)
		if tc.bearer != "" {
			request.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		api.ServeHTTP(httptest.NewRecorder(), request)
		if got != tc.want {
			t.Errorf("%s: caller = %+v, want %+v", name, got, tc.want)
		}
	}
}
