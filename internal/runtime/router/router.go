// Package router is the one place an API route is registered.
// WO-413: the mux is private, so a route cannot be added without going through the guards here.
package router

import (
	"net/http"
	"slices"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-413: the two token roles a guard admits.
const (
	// WO-413: admitted on every route.
	RoleOperator = "operator"
	// WO-413: admitted on worker routes only.
	RoleWorker = "worker"
)

// WO-413: the path anyone may call.
const healthPattern = "GET /healthz"

// Principal is who a bearer token stands for.
// WO-413: the router needs nothing else about a token.
type Principal struct {
	// WO-413: the token's ID.
	ID string
	// WO-413: the token's role.
	Role string
	// WO-419: the channel roles the token file grants.
	ChannelRoles []string
	// WO-420: the capabilities the token file grants.
	Capabilities []string
}

// Gate authenticates requests. It is given to the router once, at construction.
type Gate interface {
	// WO-413: returns who is calling, or writes the refusal itself and returns false.
	Authenticate(w http.ResponseWriter, r *http.Request) (Principal, bool)
	// WO-413: writes the refusal for a role the route does not admit.
	Forbid(w http.ResponseWriter, principal Principal)
}

// Check names one thing a worker route has to establish about its caller.
// WO-413: the work orders that follow enforce them, each with its own test.
type Check string

// Route is one row of the worker table.
type Route struct {
	// WO-413: method and path.
	Pattern string
	// WO-413: cannot run without a caller.
	Handle func(http.ResponseWriter, *http.Request, store.Caller)
	// WO-413: what the route must establish.
	Checks []Check
}

// Router serves the API. Operator, Worker and Health are the only ways to add a route.
type Router struct {
	// WO-413: private, and never handed out.
	mux *http.ServeMux
	// WO-413: nil only for a router built by NewWithoutAuth.
	gate Gate
	// WO-413: the patterns registered as operator-only.
	operator []string
	// WO-413: set once the worker table is registered.
	hasWorkers bool
}

// New builds a router that authenticates every operator and worker route with gate.
// WO-413: a missing gate is a programming error, never a router that lets everyone in.
func New(gate Gate) *Router {
	if gate == nil {
		panic("router: a gate is required; use NewWithoutAuth to run without authentication")
	}
	return &Router{mux: http.NewServeMux(), gate: gate}
}

// NewWithoutAuth builds a router for a server with authentication disabled.
// WO-413: running open is a choice made by name.
func NewWithoutAuth() *Router {
	return &Router{mux: http.NewServeMux()}
}

// WO-413: serves whatever was registered.
func (router *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	router.mux.ServeHTTP(w, r)
}

// Health registers the one open route.
// WO-413: the pattern is fixed, so nothing else can be opened this way.
func (router *Router) Health(handler http.HandlerFunc) {
	router.mux.HandleFunc(healthPattern, handler)
}

// Operator registers a route only an operator token may call.
// WO-413: the guard is applied here, so no caller can leave it out.
func (router *Router) Operator(pattern string, handler http.HandlerFunc) {
	router.operator = append(router.operator, pattern)
	router.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if router.gate != nil {
			principal, ok := router.gate.Authenticate(w, r)
			if !ok {
				return
			}
			if principal.Role != RoleOperator {
				router.gate.Forbid(w, principal)
				return
			}
		}
		handler(w, r)
	})
}

// OperatorRoutes lists what was registered through Operator.
// WO-413: tests check every one of them against the running handler.
func (router *Router) OperatorRoutes() []string {
	return slices.Clone(router.operator)
}

// Worker registers the worker table. A row that names no check stops the server.
// WO-413: the caller handed to a handler is derived here, from the token, and nowhere else.
func (router *Router) Worker(table []Route) {
	// WO-413: one table, so the tests that read it see every worker route.
	if router.hasWorkers {
		panic("worker routes are already registered")
	}
	router.hasWorkers = true
	for _, route := range table {
		if len(route.Checks) == 0 {
			panic("worker route names no check: " + route.Pattern)
		}
		handle := route.Handle
		router.mux.HandleFunc(route.Pattern, func(w http.ResponseWriter, r *http.Request) {
			if router.gate == nil {
				handle(w, r, store.LocalCaller())
				return
			}
			principal, ok := router.gate.Authenticate(w, r)
			if !ok {
				return
			}
			switch principal.Role {
			case RoleOperator:
				handle(w, r, store.OperatorCaller())
			case RoleWorker:
				// An empty ID yields the empty caller, which every store call refuses.
				handle(w, r, store.WorkerCaller(principal.ID, principal.ChannelRoles...).WithCapabilities(principal.Capabilities))
			default:
				router.gate.Forbid(w, principal)
			}
		})
	}
}
