package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-489@v2: where printing escapes a character of the signed answer, the output says the printed answer differs
func TestAskSaysWhenPrintingChangedTheAnswer(t *testing.T) {
	for payload, want := range map[string]bool{
		"{\"branch\":\"a\u202eb\"}": true,  // a hidden character, printed as its escape
		`{"branch":"<a&b>"}`:        false, // escaped by any JSON encoder, the same value
		`{"branch":"main"}`:         false,
	} {
		var out bytes.Buffer
		if err := writeAskJSON(&out, askExchange{Answer: model.Envelope{Payload: json.RawMessage(payload)}}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), `"answer_redacted": true`); got != want {
			t.Errorf("%q: answer_redacted = %v, want %v", payload, got, want)
		}
	}
}
