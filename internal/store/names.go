package store

import (
	"fmt"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-516@v1: refuses the first name outside the rule, naming it and what it may hold; one left empty is judged by the
// checks for required fields
func namesKeepRule(fields ...sizedField) error {
	for _, field := range fields {
		if field.value != "" && !model.ValidName(field.value) {
			return fmt.Errorf("invalid %s: %s", field.name, model.NameRule)
		}
	}
	return nil
}

// WO-516@v1: channel and participant names are typed into commands; roles and the display name are not
func channelNames(channel model.Channel) []sizedField {
	names := []sizedField{{"channel_id", channel.ChannelID}}
	for _, participant := range channel.AllowedParticipants {
		names = append(names, sizedField{"allowed_participants", participant})
	}
	for _, agent := range channel.AllowedAgents {
		names = append(names, sizedField{"allowed_agents", agent})
	}
	return names
}
