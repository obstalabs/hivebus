package store

import (
	"errors"
	"fmt"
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
