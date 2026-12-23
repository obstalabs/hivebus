package model

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// WO-414: the one form of an ID: ASCII, a letter or digit first, 1 to 128 characters. Compared byte for byte.
var (
	idForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/-]{0,127}$`)
	// WO-414: a session ID appears in a URL path, so it holds no slash.
	sessionIDForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)
)

// IDCheck is one value and the rule it must meet.
// WO-414: the store lists these for each write, so a refusal reads the same everywhere.
type IDCheck struct {
	// WO-414: the name used in the refusal.
	Field string
	// WO-414: the value as given; it is never trimmed.
	Value string
	// WO-414: which rule applies; the zero value is the ID form.
	Kind IDKind
}

// IDKind selects the rule.
// WO-414: identifiers have a form, session identifiers a narrower one, labels only refuse padding and controls.
type IDKind int

// WO-414: the three rules.
const (
	// WO-414: token, participant, worker and agent IDs.
	IDKindID IDKind = iota
	// WO-414: session IDs.
	IDKindSession
	// WO-414: repository, role, capability and handle.
	IDKindLabel
)

// ValidateIDs refuses the first value outside its rule. An empty value is left to the required-field checks.
// WO-414: the message holds "must be a", which the API answers with 400.
func ValidateIDs(checks ...IDCheck) error {
	for _, check := range checks {
		if check.Value == "" {
			continue
		}
		switch check.Kind {
		case IDKindLabel:
			if strings.TrimSpace(check.Value) != check.Value || strings.ContainsFunc(check.Value, unicode.IsControl) {
				return fmt.Errorf("%s must be a valid label (no control characters or surrounding space): %q",
					check.Field, check.Value)
			}
		case IDKindSession:
			if !sessionIDForm.MatchString(check.Value) {
				return fmt.Errorf("%s must be a valid session ID (letters, digits and . _ : @ -, 1 to 128): %q",
					check.Field, check.Value)
			}
		default:
			if !ValidID(check.Value) {
				return fmt.Errorf("%s must be a valid ID (letters, digits and . _ : @ / -, 1 to 128): %q",
					check.Field, check.Value)
			}
		}
	}
	return nil
}

// ValidID reports whether value has the ID form.
// WO-414: also used to list what was stored before the form existed.
func ValidID(value string) bool { return idForm.MatchString(value) }

// Labels builds label checks for a list.
// WO-414: roles and capabilities arrive as lists.
func Labels(field string, values []string) []IDCheck {
	checks := make([]IDCheck, 0, len(values))
	for _, value := range values {
		checks = append(checks, IDCheck{Field: field, Value: value, Kind: IDKindLabel})
	}
	return checks
}
