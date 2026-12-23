package model

import "testing"

// WO-10: a complete approved context passes
func TestAuthorizationContextValidateAcceptsApprovedClarification(t *testing.T) {
	t.Helper()

	context := sampleAuthorizationContext()
	context.RequestClass = AuthorizationRequestClarification
	context.RequestedScope = "thread.reply"
	context.ApprovalState = AuthorizationApproved

	if err := context.Validate(AuthorizationRequestClarification); err != nil {
		t.Fatalf("Validate(clarification) error = %v", err)
	}
}

// WO-10: a denial must say why
func TestAuthorizationContextValidateRejectsDeniedWithoutReason(t *testing.T) {
	t.Helper()

	context := sampleAuthorizationContext()
	context.ApprovalState = AuthorizationDenied
	context.RefusalReason = ""

	if err := context.Validate(AuthorizationRequestCapability); err == nil {
		t.Fatal("Validate(capability) expected an error")
	}
}

// WO-10: a structured question passes
func TestClarificationRequestPayloadValidateAcceptsStructuredAuthorization(t *testing.T) {
	t.Helper()

	payload := ClarificationRequestPayload{
		Question: "Did the incident start after the 07:30 deployment?",
		Round:    1,
		Authorization: AuthorizationContext{
			SenderParticipantID:   "agent.field.nullbot",
			ParticipantMembership: ParticipantMembershipThreadParticipant,
			RequestedScope:        "thread.reply",
			RequestClass:          AuthorizationRequestClarification,
			ApprovalState:         AuthorizationNotRequired,
			ExpiresAt:             "2026-04-17T09:00:00Z",
		},
	}

	if err := payload.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

// WO-10: a valid context for tests
func sampleAuthorizationContext() AuthorizationContext {
	return AuthorizationContext{
		SenderParticipantID:   "collector.nullbot",
		ParticipantMembership: ParticipantMembershipThreadParticipant,
		RequestedScope:        "capability.install.go-testing",
		RequestClass:          AuthorizationRequestCapability,
		ApprovalState:         AuthorizationApproved,
		ExpiresAt:             "2026-04-18T06:00:00Z",
	}
}
