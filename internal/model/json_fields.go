package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// RefuseRepeatedFields refuses a JSON value that gives one field twice in an object, at any depth.
// WO-414: the decoder keeps the last of two equal fields, matching names without case, so a value could
// read one way and load another. Run after a successful decode, so every value is a single token.
// WO-422@v2: shared by the token file and worker payloads.
func RefuseRepeatedFields(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber() // WO-438: a number that does not fit a float64 is still one value
	first, err := decoder.Token()
	if err != nil {
		return err
	}
	if opened, ok := first.(json.Delim); ok {
		return refuseRepeatedIn(decoder, opened)
	}
	return nil
}

// WO-418@v2: reads to the end of the object or list that was just opened.
func refuseRepeatedIn(decoder *json.Decoder, opened json.Delim) error {
	var seen []string
	for decoder.More() {
		if opened == json.Delim('{') {
			name, err := decoder.Token()
			if err != nil {
				return err
			}
			key, _ := name.(string)
			// EqualFold, because that is how the decoder matches a name to a field.
			if slices.ContainsFunc(seen, func(other string) bool { return strings.EqualFold(other, key) }) {
				return fmt.Errorf("invalid: field %q appears twice in one object", key)
			}
			seen = append(seen, key)
		}
		value, err := decoder.Token()
		if err != nil {
			return err
		}
		if delim, ok := value.(json.Delim); ok {
			if err := refuseRepeatedIn(decoder, delim); err != nil {
				return err
			}
		}
	}
	_, err := decoder.Token() // the closing bracket
	return err
}
