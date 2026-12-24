package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-413@v2: admits the principal it holds; a nil principal stands for a request without a valid token.
type fakeGate struct{ principal *Principal }

// WO-413@v2: refuses as the real gate does when there is no principal.
func (g fakeGate) Authenticate(w http.ResponseWriter, _ *http.Request) (Principal, bool) {
	if g.principal == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return Principal{}, false
	}
	return *g.principal, true
}

// WO-413@v2: a refused role answers 403.
func (g fakeGate) Forbid(w http.ResponseWriter, _ Principal) { w.WriteHeader(http.StatusForbidden) }

// WO-413@v2: who reaches a handler, and with which caller.
func TestGuardsAndCallers(t *testing.T) {
	worker := &Principal{ID: "worker-a", Role: RoleWorker}
	operator := &Principal{ID: "op", Role: RoleOperator}
	const notReached = -1

	for name, tc := range map[string]struct {
		router     *Router
		workerCode int
		caller     store.Caller
		opCode     int
	}{
		"no token":      {New(fakeGate{}), http.StatusUnauthorized, store.Caller{}, http.StatusUnauthorized},
		"worker":        {New(fakeGate{worker}), http.StatusOK, store.WorkerCaller("worker-a"), http.StatusForbidden},
		"operator":      {New(fakeGate{operator}), http.StatusOK, store.OperatorCaller(), http.StatusOK},
		"unknown role":  {New(fakeGate{&Principal{ID: "x", Role: "other"}}), http.StatusForbidden, store.Caller{}, http.StatusForbidden},
		"nameless":      {New(fakeGate{&Principal{Role: RoleWorker}}), http.StatusOK, store.Caller{}, http.StatusForbidden},
		"auth disabled": {NewWithoutAuth(), http.StatusOK, store.LocalCaller(), http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			var got store.Caller
			reached := notReached
			tc.router.Worker([]Route{{
				Pattern: "POST /worker",
				Handle:  func(_ http.ResponseWriter, _ *http.Request, caller store.Caller) { got, reached = caller, 1 },
				Checks:  []Check{"probe"},
			}})
			tc.router.Operator("POST /operator", func(http.ResponseWriter, *http.Request) {})
			tc.router.Health(func(http.ResponseWriter, *http.Request) {})

			status := func(method, path string) int {
				response := httptest.NewRecorder()
				tc.router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
				return response.Code
			}
			if code := status(http.MethodPost, "/worker"); code != tc.workerCode {
				t.Errorf("worker route = %d, want %d", code, tc.workerCode)
			}
			if (reached == 1) != (tc.workerCode == http.StatusOK) || got != tc.caller {
				t.Errorf("caller = %+v (reached %v), want %+v", got, reached == 1, tc.caller)
			}
			if code := status(http.MethodPost, "/operator"); code != tc.opCode {
				t.Errorf("operator route = %d, want %d", code, tc.opCode)
			}
			if code := status(http.MethodGet, "/healthz"); code != http.StatusOK {
				t.Errorf("health = %d, want open", code)
			}
		})
	}
}

// WO-413@v2: neither a row without checks nor a router without a gate can be built by accident.
func TestRouterRefusesAnUnguardedConstruction(t *testing.T) {
	for name, build := range map[string]func(){
		"row without a check": func() { NewWithoutAuth().Worker([]Route{{Pattern: "POST /x"}}) },
		"nil gate":            func() { New(nil) },
		"second worker table": func() {
			router := NewWithoutAuth()
			router.Worker(nil)
			router.Worker(nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("want a panic")
				}
			}()
			build()
		})
	}
}
