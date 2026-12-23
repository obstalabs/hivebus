package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-422: a signature cannot be rewritten, so a signed envelope that states a field wrongly is refused.
var errSignedEnvelopeField = errors.New("a signed envelope must match what the server records")

// WO-422: whether changing a field would break a signature.
func signed(envelope model.Envelope) bool {
	return envelope.Security.Signed || envelope.Security.Signature != ""
}

// WO-422: a worker does not say who it is or what was verified. An absent sender is filled, verified and
// promotion status are the server's, and a sender that is not the caller is left for the caller's own
// check to refuse. Operator and local callers state their own.
func (c Caller) stampEnvelope(envelope *model.Envelope) error {
	if c.kind != callerWorker {
		return nil
	}
	// WO-438: before anything is read from the payload.
	if err := exactPayload(envelope.Type, envelope.Payload); err != nil {
		return fmt.Errorf("invalid payload: %w", err)
	}
	if signed(*envelope) {
		if envelope.From != c.id || envelope.Trace.Verified || envelope.Trace.PromotionStatus != "" {
			return fmt.Errorf("%w: from, trace.verified, trace.promotion_status", errSignedEnvelopeField)
		}
		return nil
	}
	if envelope.From == "" {
		envelope.From = c.id
	}
	envelope.Trace.Verified = false
	envelope.Trace.PromotionStatus = ""
	return nil
}

// WO-422: a worker's clarification carries the authorization the server writes, never its own. The payload
// is decoded and rebuilt, so nothing the decoder would pass over survives.
func (c Caller) stampClarification(envelope *model.Envelope, task model.Envelope) error {
	if c.kind != callerWorker {
		return nil
	}
	var payload model.ClarificationRequestPayload
	if err := decodeExactly(envelope.Payload, &payload, clarificationFields); err != nil {
		return fmt.Errorf("invalid clarification payload: %w", err)
	}
	scope := task.Capability
	if strings.TrimSpace(scope) == "" {
		scope = "task"
	}
	written := model.AuthorizationContext{
		SenderParticipantID:   c.id,
		ParticipantMembership: model.ParticipantMembershipThreadParticipant,
		RequestedScope:        scope,
		RequestClass:          model.AuthorizationRequestClarification,
		ApprovalState:         model.AuthorizationPending,
		ExpiresAt:             payload.Authorization.ExpiresAt,
	}
	if signed(*envelope) {
		if payload.Authorization != written {
			return fmt.Errorf("%w: authorization", errSignedEnvelopeField)
		}
	}
	payload.Authorization = written
	// WO-438: a question has text and a round.
	if err := payload.Validate(); err != nil {
		return fmt.Errorf("invalid clarification payload: %w", err)
	}
	if signed(*envelope) {
		return nil
	}
	rebuilt, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal clarification payload: %w", err)
	}
	envelope.Payload = rebuilt
	return nil
}

// WO-438: a worker's payload says one thing: no field given twice, no byte or character the decoder would
// replace, and in a final result the fields the server reads are under their own names and of their types.
// Its other fields are the worker's own.
func exactPayload(kind model.MessageType, data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("text must be valid UTF-8")
	}
	var written any
	if err := json.Unmarshal(data, &written); err != nil {
		return err
	}
	// half a surrogate pair decodes to U+FFFD, which the worker did not write
	literal := bytes.ContainsRune(data, utf8.RuneError) || bytes.Contains(bytes.ToLower(data), []byte(`\ufffd`))
	if !literal && holdsRune(written, utf8.RuneError) {
		return errors.New("text must be valid Unicode")
	}
	if err := model.RefuseRepeatedFields(data); err != nil {
		return err
	}
	fields, object := written.(map[string]any)
	if kind != model.MessageTypeTaskResultFinal || !object {
		return nil
	}
	for name := range fields {
		for _, known := range []string{"status", "summary", "tools_used"} {
			if name != known && strings.EqualFold(name, known) {
				return fmt.Errorf("unknown field %q: the field is %q", name, known)
			}
		}
	}
	var result model.TaskResultFinalPayload
	return json.Unmarshal(data, &result)
}

// WO-438: whether any name or string of a decoded value holds r.
func holdsRune(value any, r rune) bool {
	switch v := value.(type) {
	case string:
		return strings.ContainsRune(v, r)
	case map[string]any:
		for name, inner := range v {
			if strings.ContainsRune(name, r) || holdsRune(inner, r) {
				return true
			}
		}
	case []any:
		for _, inner := range v {
			if holdsRune(inner, r) {
				return true
			}
		}
	}
	return false
}

// WO-422: the field names of a clarification payload, as written. The decoder also takes them in another
// case, and a signed payload is stored as sent.
var clarificationFields = []string{
	"question", "round", "authorization", "sender_participant_id", "participant_membership", "requested_scope",
	"request_class", "approval_state", "expires_at", "refusal_reason",
}

// WO-422: one JSON object that decodes to exactly what it says: known fields under their own names, none
// given twice, no null and no character the decoder had to replace.
func decodeExactly(data []byte, into any, names []string) error {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("an object is required")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("invalid object: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("invalid object: trailing data")
	}
	var written any
	if err := json.Unmarshal(data, &written); err != nil {
		return fmt.Errorf("invalid object: %w", err)
	}
	if err := refuseUnwritten(written, names); err != nil {
		return err
	}
	return model.RefuseRepeatedFields(data)
}

// WO-422: refuses what a decoder would accept and then store as something else.
func refuseUnwritten(value any, names []string) error {
	switch v := value.(type) {
	case nil:
		return errors.New("invalid object: null is not a value here")
	case string:
		// invalid UTF-8 and half a surrogate pair both arrive as this character
		if strings.ContainsRune(v, utf8.RuneError) {
			return errors.New("invalid object: text must be valid Unicode without U+FFFD")
		}
	case map[string]any:
		for name, inner := range v {
			if !slices.Contains(names, name) {
				return fmt.Errorf("invalid object: unknown field %q", name)
			}
			if err := refuseUnwritten(inner, names); err != nil {
				return err
			}
		}
	case []any:
		for _, inner := range v {
			if err := refuseUnwritten(inner, names); err != nil {
				return err
			}
		}
	}
	return nil
}
