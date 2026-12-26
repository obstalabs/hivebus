package store

import (
	"log"
	"sync"
)

// WO-483@v1: an earlier version stored messages whose ID no client can name, so they can never be acknowledged. An
// inbox leaves them out, so that they take none of its room, and they expire like any other. Each gets one line on the
// server's error output, which holds the record number and nothing a sender chose.

// WO-483@v1: how many such records one process writes a line for, so that a database full of them cannot fill a log
const namelessLineLimit = 1000

// WO-483@v1: the records that have had their line; kept here so that the store's own fields stay as they are
var nameless = struct {
	sync.Mutex
	said map[namelessRecord]bool
}{said: map[namelessRecord]bool{}}

type namelessRecord struct {
	store *Store
	row   int64
}

// WO-483@v1: writes the line for a record the first time it is met
func (s *Store) sayNameless(row int64) {
	nameless.Lock()
	defer nameless.Unlock()

	key := namelessRecord{store: s, row: row}
	if nameless.said[key] || len(nameless.said) >= namelessLineLimit {
		return
	}
	nameless.said[key] = true
	log.Printf("hivebus: message record %d has an ID no client can acknowledge; inboxes leave it out", row)
}
