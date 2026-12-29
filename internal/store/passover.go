package store

import "sync"

// WO-464@v2: a task a poll cannot offer is passed over, so that it holds up nothing else, and gets one line on the
// server's error output. Nothing in the database is changed for it.

// WO-464@v2: how many passed-over records one process writes a line for
const passedOverLimit = 1000

// WO-464@v2: why a poll cannot offer a record
type passReason uint8

// WO-464@v2: the two reasons a line can give
const (
	cannotBeOffered passReason = iota
	paddedTaskID
)

// WO-464@v2: the fixed words of a reason, which hold nothing from the record
func (why passReason) String() string {
	if why == paddedTaskID {
		return "holds a message ID with white space at its edge, which no acceptance can name"
	}
	return "cannot be offered"
}

// WO-464@v2: one record a poll passed over. Both fields have a fixed size, so what a poll keeps, also while it holds
// the write lock, cannot be grown by anything a sender stored.
type passedRecord struct {
	sequence int64
	why      passReason
}

// WO-464@v2: what one poll passed over, in the order seen: one more than the limit at most, so that a damaged database
// cannot grow a poll that may hold the write lock. The extra one is what shows that there are more.
type passedRecords struct {
	limit   int
	records []passedRecord
}

// WO-464@v2: keeps a record while there is room
func (p *passedRecords) add(sequence int64, why passReason) {
	if len(p.records) <= p.limit {
		p.records = append(p.records, passedRecord{sequence: sequence, why: why})
	}
}

// WO-464@v2: the records that have had their line, so that each gets one; forgotten on restart
type reportedRecords struct {
	mu       sync.Mutex
	limit    int
	seen     map[int64]bool
	saidFull bool
}

// WO-464@v2: an empty set with the standard limit
func newReportedRecords() *reportedRecords {
	return &reportedRecords{limit: passedOverLimit, seen: map[int64]bool{}}
}

// WO-464@v2: say is true the first time a record is seen; sayFull is true the one time a record finds no room.
// The caller holds mu.
func (r *reportedRecords) first(sequence int64) (say bool, sayFull bool) {
	if r.seen[sequence] {
		return false, false
	}
	if len(r.seen) >= r.limit {
		sayFull = !r.saidFull
		r.saidFull = true
		return false, sayFull
	}
	r.seen[sequence] = true

	return true, false
}

// WO-464@v2: writes the lines for what one poll passed over, after its transaction. The lock is held while writing, so
// that the line saying there are more comes after every line before it. A line holds the record number and a fixed
// reason: nothing a sender chose.
func (s *Store) reportPassedOver(passed []passedRecord) {
	if len(passed) == 0 {
		return
	}
	s.reported.mu.Lock()
	defer s.reported.mu.Unlock()

	for _, record := range passed {
		say, sayFull := s.reported.first(record.sequence)
		switch {
		case say:
			s.logf("hivebus: record %d %s; poll passes over it", record.sequence, record.why)
		case sayFull:
			s.logf("hivebus: more than %d records cannot be offered; poll passes over the rest without a line",
				s.reported.limit)
		}
	}
}
