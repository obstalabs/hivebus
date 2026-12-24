package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/obstalabs/hivebus/internal/model"
)

// The ID form is checked where the store writes, not in model validation: that also runs on replay,
// and threads stored before the form existed must still load.

// WO-414: the participants a new thread brings in.
func validateThreadIDs(thread model.Thread) error {
	var checks []model.IDCheck
	for _, participant := range thread.Participants {
		checks = append(checks, model.IDCheck{Field: "participant.id", Value: participant.ID})
		if participant.Agent != nil {
			checks = append(checks, model.IDCheck{Field: "participant.agent.agent_id", Value: participant.Agent.AgentID})
		}
		checks = append(checks, model.Labels("participant.capabilities", participant.Capabilities)...)
	}
	return model.ValidateIDs(checks...)
}

// WO-414: who an envelope says it is from and for, and the capability it asks for.
func validateEnvelopeIDs(envelope model.Envelope) error {
	checks := []model.IDCheck{
		{Field: "from", Value: envelope.From},
		{Field: "recipient", Value: envelope.Recipient},
		{Field: "capability", Value: envelope.Capability, Kind: model.IDKindLabel},
	}
	for _, to := range envelope.To {
		checks = append(checks, model.IDCheck{Field: "to", Value: to})
	}
	return model.ValidateIDs(checks...)
}

// WO-414: what an agent states about itself when it registers or heartbeats.
func validateSessionIDs(payload model.AgentSessionPayload) error {
	checks := []model.IDCheck{
		{Field: "agent_id", Value: payload.AgentID},
		{Field: "participant_id", Value: payload.ParticipantID},
		{Field: "session_id", Value: payload.SessionID, Kind: model.IDKindSession},
		{Field: "replaces_session_id", Value: payload.ReplacesSessionID, Kind: model.IDKindSession},
		{Field: "handle", Value: payload.Handle, Kind: model.IDKindLabel},
		{Field: "repository", Value: payload.Repository, Kind: model.IDKindLabel},
	}
	checks = append(checks, model.Labels("capabilities", payload.Capabilities)...)
	checks = append(checks, model.Labels("roles", payload.Roles)...)
	return model.ValidateIDs(checks...)
}

// WO-414: who a directed message is from and for.
func validateMessageIDs(input AgentMessageInput) error {
	return model.ValidateIDs(
		model.IDCheck{Field: "sender_session_id", Value: input.SenderSessionID, Kind: model.IDKindSession},
		model.IDCheck{Field: "sender_participant_id", Value: input.SenderParticipantID},
		model.IDCheck{Field: "target_participant_id", Value: input.TargetParticipantID},
		model.IDCheck{Field: "target_handle", Value: input.TargetHandle, Kind: model.IDKindLabel},
		model.IDCheck{Field: "repository", Value: input.Repository, Kind: model.IDKindLabel},
	)
}

// WO-414: who a channel admits.
func validateChannelIDs(channel model.Channel) error {
	var checks []model.IDCheck
	for _, id := range channel.AllowedParticipants {
		checks = append(checks, model.IDCheck{Field: "allowed_participants", Value: id})
	}
	for _, id := range channel.AllowedAgents {
		checks = append(checks, model.IDCheck{Field: "allowed_agents", Value: id})
	}
	checks = append(checks, model.Labels("allowed_roles", channel.AllowedRoles)...)
	return model.ValidateIDs(checks...)
}

// OutOfFormAddressees lists the IDs outside the form that queued messages and unfinished tasks are addressed to.
// WO-414: that work can no longer be delivered; the upgrade step (WO-425) names it once.
func (s *Store) OutOfFormAddressees(ctx context.Context) ([]string, error) {
	return outOfFormAddressees(ctx, s.db)
}

// WO-425@v4: the same list inside the upgrade's transaction.
func outOfFormAddressees(ctx context.Context, q querier) ([]string, error) {
	found := map[string]bool{}
	collect := func(query string, args []any, ids func(string) []string) error {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("list addressees: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				return fmt.Errorf("list addressees: %w", err)
			}
			for _, id := range ids(value) {
				if !model.ValidID(id) {
					found[id] = true
				}
			}
		}
		return rows.Err()
	}

	if err := collect(`SELECT DISTINCT target_participant_id FROM agent_messages WHERE state = ?`,
		[]any{string(model.DeliveryReceiptQueued)},
		func(id string) []string { return []string{id} }); err != nil {
		return nil, err
	}
	// A task is open until a lease on it completed or a final result answers it.
	if err := collect(`SELECT payload_json FROM thread_events
		WHERE event_kind = ? AND json_extract(CAST(payload_json AS TEXT), '$.type') = ?
		AND message_id NOT IN (SELECT task_message_id FROM worker_leases WHERE status = ?)
		AND message_id NOT IN (
			SELECT json_extract(CAST(payload_json AS TEXT), '$.reply_to') FROM thread_events
			WHERE event_kind = ? AND json_extract(CAST(payload_json AS TEXT), '$.type') = ?
			AND json_extract(CAST(payload_json AS TEXT), '$.reply_to') IS NOT NULL)`,
		[]any{
			eventKindEnvelopeAppended, string(model.MessageTypeTaskRequest), string(LeaseStatusCompleted),
			eventKindEnvelopeAppended, string(model.MessageTypeTaskResultFinal),
		},
		func(payload string) []string {
			var envelope model.Envelope
			if json.Unmarshal([]byte(payload), &envelope) != nil {
				return nil
			}
			if envelope.Recipient == "" {
				return envelope.To
			}
			return append(envelope.To, envelope.Recipient)
		}); err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(found))
	for id := range found {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}
