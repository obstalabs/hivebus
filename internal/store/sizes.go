package store

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-492@v1: what a sender may put into one message and into the names and IDs that are printed with it.
const (
	// MaxMessageBodyBytes leaves room for the largest message a released client creates: an `ask` query of 25,429
	// bytes, a 4096-byte question whose characters each take six in JSON. An `answer` stays near 9 KiB.
	MaxMessageBodyBytes = 64 << 10
	// MaxIDBytes bounds each name and ID a sender chooses.
	MaxIDBytes = 256
)

// ErrTooLarge marks a body, name or ID over its limit.
// WO-492@v1: the server answers 413 for this
var ErrTooLarge = errors.New("too large")

type sizedField struct{ name, value string }

// WO-492@v1: refuses the first field over the limit, naming it
func withinLimit(limit int, fields ...sizedField) error {
	for _, field := range fields {
		if len(field.value) > limit {
			return fmt.Errorf("%s is %w: %d bytes, at most %d", field.name, ErrTooLarge, len(field.value), limit)
		}
	}
	return nil
}

// WO-530@v1: what one inbox reply and one channel may hold
const (
	// InboxReplyBytes is what the messages of one inbox reply take at most, as written. A client reads at most 64 MiB,
	// and the largest batch of messages this release stores takes under 13 MiB.
	InboxReplyBytes = 16 << 20
	// MaxChannelDescriptionBytes bounds a channel's description.
	MaxChannelDescriptionBytes = 4 << 10
	// MaxChannelListEntries bounds each list of who may use a channel.
	MaxChannelListEntries = 1024
)

// WO-530@v1: a channel is loaded for every message sent through it and returned whole, so what it holds is bounded
func channelWithinLimits(channel model.Channel) error {
	texts := append(channelNames(channel), sizedField{"display_name", channel.DisplayName})
	for _, role := range channel.AllowedRoles {
		texts = append(texts, sizedField{"allowed_roles", role})
	}
	if err := withinLimit(MaxIDBytes, texts...); err != nil {
		return err
	}
	if err := withinLimit(MaxChannelDescriptionBytes, sizedField{"description", channel.Description}); err != nil {
		return err
	}
	for name, entries := range map[string]int{
		"allowed_participants": len(channel.AllowedParticipants),
		"allowed_agents":       len(channel.AllowedAgents),
		"allowed_roles":        len(channel.AllowedRoles),
	} {
		if entries > MaxChannelListEntries {
			return fmt.Errorf("%s is %w: %d entries, at most %d", name, ErrTooLarge, entries, MaxChannelListEntries)
		}
	}
	return nil
}

// WO-530@v1: what a record adds to an inbox reply, as the server writes it. A body over the whole limit is not encoded
// to be measured: encoding only makes it longer.
func replySize(record AgentMessageRecord) (int, error) {
	if len(record.Message.Body) > InboxReplyBytes {
		return len(record.Message.Body), nil
	}
	encoded, err := json.MarshalIndent(record, "    ", "  ")
	if err != nil {
		return 0, fmt.Errorf("measure inbox record: %w", err)
	}
	return len(encoded), nil
}
