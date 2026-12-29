package cli

import (
	"fmt"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-516@v1: agents copy names from what these commands print into their next command. A server older than this release
// stores any name, so the commands apply the server's name rule to what they print and to their own flags.

// WO-516@v1: releases before this one give a read at most this many messages, oldest first, so when none of them can be
// shown, nothing behind them can be read until they expire
const olderServerRead = 32

// WO-516@v1: a read that will keep bringing the same messages, none of which can be shown
type heldUpError struct{ leftOut int }

// WO-516@v1: says why and what helps
func (e heldUpError) Error() string {
	return fmt.Sprintf("%d messages left out: their names are outside the rule (%s; at most %d bytes), and a server "+
		"older than hivebus 0.4.0 shows nothing behind them until they expire; ask your user to update the server",
		e.leftOut, model.NameRule, store.MaxIDBytes)
}

// WO-516@v3: said in place of a sender name the server holds back; there is nobody to reply to by name
const senderNotShown = "the sender's name is not shown: it is outside the name rule"

// WO-516@v1: says which flag, and what a name may hold
func nameRefusal(flag string) error {
	return fmt.Errorf("invalid --%s: %s", flag, model.NameRule)
}

// WO-516@v1: leaves out each message that carries a name outside the rule, counting them, so that it is neither printed
// nor acknowledged; a session name outside it is not printed either
func leaveOutMisnamed(response *boardroomInboxResponse) {
	kept := response.Messages[:0]
	for _, record := range response.Messages {
		record.Message.SenderNote = ""
		if record.Message.SenderParticipantID == "" {
			record.Message.SenderNote = senderNotShown
		}
		if printableNames(record.Message) {
			kept = append(kept, record)
		}
	}
	response.LeftOut = len(response.Messages) - len(kept)
	response.Messages = kept

	session := &response.Session
	for _, name := range []*string{&session.AgentID, &session.SessionID, &session.ParticipantID} {
		if *name != "" && !usableName(*name) {
			*name = ""
		}
	}
	if len(session.InstallationID) > store.MaxIDBytes { // WO-521@v1
		session.InstallationID = ""
	}
}

// WO-516@v2: a time or a state is a few dozen bytes; a longer one is free text a server chose
const printedWordLimit = 64

// WO-516@v2: empties every time and state a server sends that is too long to be one
func emptyLongWords(response *boardroomInboxResponse) {
	session := &response.Session
	words := []*string{&session.DeliveryMode, &session.SessionStatus, &session.LeaseExpiresAt, &session.RegisteredAt,
		&session.LastSeenAt}
	for index := range response.Messages {
		message := &response.Messages[index].Message
		words = append(words, &message.CreatedAt, &message.ExpiresAt, &message.State)
	}
	for _, word := range words {
		if len(*word) > printedWordLimit {
			*word = ""
		}
	}
}

// WO-521@v1: an older server bounds no name; one longer than this release stores is outside the rule too
func usableName(name string) bool { return len(name) <= store.MaxIDBytes && model.ValidName(name) }

// WO-516@v1: whether every name and ID of a message is one an agent may copy into a command; an empty one is not typed
func printableNames(message boardroomAgentMessage) bool {
	for _, name := range []string{
		message.SenderParticipantID, message.SenderSessionID, message.TargetParticipantID, message.TargetAgentID,
		message.ChannelID,
	} {
		if name != "" && !usableName(name) {
			return false
		}
	}
	return message.MessageID == "" || model.ValidMessageID(message.MessageID)
}
