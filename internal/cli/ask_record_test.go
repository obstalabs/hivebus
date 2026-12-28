package cli

import (
	"fmt"
	"testing"
)

// WO-108@v2: two replies of one read may carry the same ID of their own; each keeps the ID the server gave it
func TestAReplyKeepsTheServersIDOfItsOwnRecord(t *testing.T) {
	batch, err := decodeAskInboxBatch([]byte(`{"messages":[
		{"message":{"message_id":"m1","body":"{\"type\":\"answer\",\"message_id\":\"r\"}"}},
		{"message":{"message_id":"m2","body":"{\"type\":\"answer\",\"message_id\":\"r\"}"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(len(batch.answers), batch.stored) != "2 [m1 m2]" {
		t.Errorf("%d replies, stored %v", len(batch.answers), batch.stored)
	}
}
