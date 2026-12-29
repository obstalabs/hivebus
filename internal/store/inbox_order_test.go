package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// WO-529@v1: a waiting message is listed in the order the server stored it. Times are kept as text that drops trailing
// zeros, so a whole second sorts after a fraction of it, and .1 after .123.
func TestInboxListsMessagesInTheOrderStored(t *testing.T) {
	st := openMessageIDStore(t)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	registerReader(t, st, base)
	var sent []string
	for _, after := range []time.Duration{0, 100 * time.Millisecond, 123 * time.Millisecond, time.Second,
		time.Second + 5*time.Millisecond} {
		id := fmt.Sprintf("m%d", len(sent))
		if err := queueWithID(st, id, base.Add(after)); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, id)
	}
	if listed := inboxIDs(t, st, base.Add(time.Minute), 32); !slices.Equal(listed, sent) {
		t.Errorf("listed %v, stored %v", listed, sent)
	}
}

// WO-529@v1: a full batch holds the oldest messages, not the ones whose times sort first as text
func TestInboxBatchHoldsTheOldestMessages(t *testing.T) {
	st := openMessageIDStore(t)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	registerReader(t, st, base)
	var sent []string
	for i := range 40 {
		id := fmt.Sprintf("m%02d", i)
		if err := queueWithID(st, id, base.Add(time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, id)
	}
	if listed := inboxIDs(t, st, base.Add(time.Minute), 32); !slices.Equal(listed, sent[:32]) {
		t.Errorf("listed %v, want the first 32 of %v", listed, sent)
	}
}

// WO-529@v1: the IDs the reader's inbox lists
func inboxIDs(t *testing.T, st *Store, now time.Time, limit int) []string {
	t.Helper()
	_, records, _, err := st.PeekAgentInbox(context.Background(), "session-b", now, limit)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, record := range records {
		ids = append(ids, record.Message.MessageID)
	}
	return ids
}
