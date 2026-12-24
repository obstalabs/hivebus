package store

import (
	"errors"
	"slices"
	"strings"
)

// WO-413@v2: a store call a worker route can reach says who is making it.
var ErrNoCaller = errors.New("store call names no caller")

// WO-413@v2: the kinds of caller; the zero value is none of them.
type callerKind int

// WO-413@v2: a caller is a worker, the operator, or local use with auth disabled.
const (
	// WO-413@v2: the zero value, refused.
	callerNone callerKind = iota
	// WO-413@v2: a worker token.
	callerWorker
	// WO-413@v2: an operator token.
	callerOperator
	// WO-413@v2: in-process use or auth disabled.
	callerLocal
)

// Caller is the identity a store call is made for.
// WO-413@v2: fields are private so that only the constructors below make a usable one.
type Caller struct {
	// WO-413@v2: none, worker, operator or local.
	kind callerKind
	// WO-413@v2: the worker token's ID.
	id string
	// WO-419@v2: the channel roles the token file grants, joined by NUL, which no role holds; a string so
	// that two callers can still be compared.
	channelRoles string
	// WO-420@v2: the capabilities the token file grants, joined the same way.
	capabilities string
	// WO-423@v3: the lease an upload was admitted under; empty until MayAddArtifact binds one.
	uploadLease string
}

// WO-420@v2: the same worker caller, holding the capabilities the token file grants it.
func (c Caller) WithCapabilities(capabilities []string) Caller {
	if c.kind == callerWorker {
		c.capabilities = strings.Join(capabilities, "\x00")
	}
	return c
}

// WO-420@v2: the granted capabilities as a list.
func (c Caller) grantedCapabilities() []string {
	if c.capabilities == "" {
		return nil
	}
	return strings.Split(c.capabilities, "\x00")
}

// WorkerCaller is a worker token; id is the token's ID.
// WO-413@v2: an empty ID names nobody, so it yields the refused zero value.
// WO-419@v2: channelRoles are what the token file grants this ID.
func WorkerCaller(id string, channelRoles ...string) Caller {
	if id == "" {
		return Caller{}
	}
	return Caller{kind: callerWorker, id: id, channelRoles: strings.Join(channelRoles, "\x00")}
}

// WO-419@v2: whether the token holds a channel role.
func (c Caller) holdsChannelRole(role string) bool {
	return role != "" && slices.Contains(strings.Split(c.channelRoles, "\x00"), role)
}

// OperatorCaller is an operator token.
// WO-413@v2: operators may use every route.
func OperatorCaller() Caller { return Caller{kind: callerOperator} }

// LocalCaller is in-process use, or a server with auth disabled.
// WO-413@v2: there is no identity to check, and that is stated rather than implied.
func LocalCaller() Caller { return Caller{kind: callerLocal} }

// WO-413@v2: refuses the zero value, so a forgotten caller fails closed.
func (c Caller) require() error {
	if c.kind == callerNone {
		return ErrNoCaller
	}
	return nil
}

// WO-415@v2: a worker acts only as the participant named by its token; operator and local callers act for anyone.
func (c Caller) actsFor(participantID string) bool {
	return c.kind != callerWorker || c.id == participantID
}
