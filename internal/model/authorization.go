package model

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// WO-10: what kind of permission a message asks for
type AuthorizationRequestClass string

// WO-10: the request classes agents may use
const (
	AuthorizationRequestClarification AuthorizationRequestClass = "clarification"
	AuthorizationRequestCapability    AuthorizationRequestClass = "capability"
	AuthorizationRequestEvidence      AuthorizationRequestClass = "evidence"
)

// WO-10: validation accepts only listed classes
var validAuthorizationRequestClasses = []AuthorizationRequestClass{
	AuthorizationRequestClarification,
	AuthorizationRequestCapability,
	AuthorizationRequestEvidence,
}

// WO-10: whether a request has been decided
type AuthorizationApprovalState string

// WO-10: the approval states, stated rather than implied
const (
	AuthorizationNotRequired AuthorizationApprovalState = "not_required"
	AuthorizationPending     AuthorizationApprovalState = "pending"
	AuthorizationApproved    AuthorizationApprovalState = "approved"
	AuthorizationDenied      AuthorizationApprovalState = "denied"
)

// WO-10: validation accepts only listed states
var validAuthorizationApprovalStates = []AuthorizationApprovalState{
	AuthorizationNotRequired,
	AuthorizationPending,
	AuthorizationApproved,
	AuthorizationDenied,
}

// WO-10: why a request was refused
type AuthorizationRefusalReason string

// WO-10: refusals are machine readable
const (
	AuthorizationUnauthorizedSender  AuthorizationRefusalReason = "unauthorized_sender"
	AuthorizationScopeMismatch       AuthorizationRefusalReason = "scope_mismatch"
	AuthorizationExpiredRequest      AuthorizationRefusalReason = "expired_request"
	AuthorizationForbiddenCapability AuthorizationRefusalReason = "forbidden_capability"
	AuthorizationMissingApproval     AuthorizationRefusalReason = "missing_approval"
)

// WO-10: validation accepts only listed reasons
var validAuthorizationRefusalReasons = []AuthorizationRefusalReason{
	AuthorizationUnauthorizedSender,
	AuthorizationScopeMismatch,
	AuthorizationExpiredRequest,
	AuthorizationForbiddenCapability,
	AuthorizationMissingApproval,
}

// WO-10: how the sender belongs to the thread
type ParticipantMembershipState string

// WO-10: the recognised kinds of membership
const (
	ParticipantMembershipThreadParticipant  ParticipantMembershipState = "thread_participant"
	ParticipantMembershipServiceParticipant ParticipantMembershipState = "service_participant"
	ParticipantMembershipNonParticipant     ParticipantMembershipState = "non_participant"
)

// WO-10: validation accepts only listed memberships
var validParticipantMembershipStates = []ParticipantMembershipState{
	ParticipantMembershipThreadParticipant,
	ParticipantMembershipServiceParticipant,
	ParticipantMembershipNonParticipant,
}

// AuthorizationContext makes sender identity, membership, scope, class, expiry,
// and approval state explicit so field agents never have to guess from prose.
// WO-10: sender, scope, expiry and approval travel with the request
type AuthorizationContext struct {
	SenderParticipantID   string                     `json:"sender_participant_id"`
	ParticipantMembership ParticipantMembershipState `json:"participant_membership"`
	RequestedScope        string                     `json:"requested_scope"`
	RequestClass          AuthorizationRequestClass  `json:"request_class"`
	ApprovalState         AuthorizationApprovalState `json:"approval_state"`
	ExpiresAt             string                     `json:"expires_at,omitempty"`
	RefusalReason         AuthorizationRefusalReason `json:"refusal_reason,omitempty"`
}

// WO-10: a context must be complete and consistent with its request
func (c AuthorizationContext) Validate(expectedClass AuthorizationRequestClass) error {
	switch {
	case strings.TrimSpace(c.SenderParticipantID) == "":
		return errors.New("sender_participant_id is required")
	case !slices.Contains(validParticipantMembershipStates, c.ParticipantMembership):
		return fmt.Errorf("unsupported participant_membership %q", c.ParticipantMembership)
	case strings.TrimSpace(c.RequestedScope) == "":
		return errors.New("requested_scope is required")
	case !slices.Contains(validAuthorizationRequestClasses, c.RequestClass):
		return fmt.Errorf("unsupported request_class %q", c.RequestClass)
	case c.RequestClass != expectedClass:
		return fmt.Errorf("expected request_class %q, got %q", expectedClass, c.RequestClass)
	case !slices.Contains(validAuthorizationApprovalStates, c.ApprovalState):
		return fmt.Errorf("unsupported approval_state %q", c.ApprovalState)
	}

	if c.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, c.ExpiresAt); err != nil {
			return fmt.Errorf("expires_at must be RFC3339: %w", err)
		}
	}

	if c.RefusalReason != "" && !slices.Contains(validAuthorizationRefusalReasons, c.RefusalReason) {
		return fmt.Errorf("unsupported refusal_reason %q", c.RefusalReason)
	}

	switch c.ApprovalState {
	case AuthorizationDenied:
		if c.RefusalReason == "" {
			return errors.New("denied authorization requires refusal_reason")
		}
	case AuthorizationApproved, AuthorizationPending, AuthorizationNotRequired:
		if c.RefusalReason != "" {
			return fmt.Errorf("%s authorization must not set refusal_reason", c.ApprovalState)
		}
	}

	if c.ParticipantMembership == ParticipantMembershipNonParticipant &&
		c.ApprovalState != AuthorizationDenied {
		return errors.New("non_participant authorization must be denied")
	}

	return nil
}

// WO-10: a question, its round and the requester's authorization
type ClarificationRequestPayload struct {
	Question      string               `json:"question"`
	Round         int                  `json:"round"`
	Authorization AuthorizationContext `json:"authorization"`
}

// WO-10: a question needs text and a valid authorization
func (p ClarificationRequestPayload) Validate() error {
	if strings.TrimSpace(p.Question) == "" {
		return errors.New("question is required")
	}
	if p.Round <= 0 {
		return errors.New("round must be positive")
	}
	return p.Authorization.Validate(AuthorizationRequestClarification)
}
