package store

import (
	"slices"
	"strings"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-420@v2: whether a task goes to a worker, for poll and claim alike. Every selector the task names must admit
// the worker: recipient, to and capability. A task that names none goes to nobody.
func taskAdmits(task model.Envelope, workerID string, holds func(capability string) bool) bool {
	recipient := strings.TrimSpace(task.Recipient)
	capability := strings.TrimSpace(task.Capability)
	if len(task.To) == 0 && recipient == "" && capability == "" {
		return false
	}
	if recipient != "" && task.Recipient != workerID {
		return false
	}
	if len(task.To) > 0 && !slices.Contains(task.To, workerID) {
		return false
	}
	return capability == "" || holds(task.Capability)
}

// WO-420@v2: the operator asking on behalf of a worker, holding what the token file grants that worker. A worker
// token keeps its own grants, and a local caller has none to hold.
func (c Caller) ForWorker(capabilities []string) Caller {
	if c.kind == callerOperator {
		c.capabilities = strings.Join(capabilities, "\x00")
	}
	return c
}

// WO-420@v2: what a poll may be offered. The worker holds what the token file grants it and what an operator
// approved; a list in the request only narrows that, and an empty one narrows nothing. Only a local caller, on a
// server without authentication, is taken at its word.
func (c Caller) pollHolds(approved, stated []string) func(string) bool {
	if c.kind == callerLocal {
		held := effectiveCapabilities(stated, approved)
		return func(capability string) bool { return slices.Contains(held, capability) }
	}
	held := effectiveCapabilities(c.grantedCapabilities(), approved)
	return func(capability string) bool {
		return slices.Contains(held, capability) && (len(stated) == 0 || slices.Contains(stated, capability))
	}
}

// WO-420@v2: what a claim is held to. A claim states no capabilities, so a local caller is not checked for them.
func (c Caller) claimHolds(approved []string) func(string) bool {
	if c.kind == callerLocal {
		return func(string) bool { return true }
	}
	held := effectiveCapabilities(c.grantedCapabilities(), approved)
	return func(capability string) bool { return slices.Contains(held, capability) }
}
