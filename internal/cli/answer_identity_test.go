package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-95@v3: a status answer says which repository, commit and branch, and nothing of whether files changed
func TestAStatusAnswerStatesNoDirty(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := answerRunner{privateKey: private, publicKey: public, logs: io.Discard, now: time.Now, random: rand.Reader,
		options: answerOptions{agentID: "a", answerTTL: time.Minute},
		resolver: resolverFunc(func(context.Context, repoStatusRequest) (repoStatusFacts, error) {
			return repoStatusFacts{HeadFull: strings.Repeat("a", 40)}, nil
		})}
	for _, asked := range []string{"repo_status", "canonical_worktree_status"} {
		query := model.Envelope{MessageID: "q", ThreadID: "t", From: "c", To: []string{"a"}, Type: model.MessageTypeQuery,
			Trace: model.Trace{CorrelationID: "c"}}
		answer, refused, err := runner.buildAnswer(context.Background(), query, askQueryPayload{QuestionType: asked})
		if err != nil || refused {
			t.Fatalf("%s: refused %v, err %v", asked, refused, err)
		}
		var fields map[string]any
		if err := json.Unmarshal(answer.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		if _, stated := fields["dirty"]; stated || fields["question_type"] != repoIdentityQuestionType {
			t.Errorf("%s: payload %s", asked, answer.Payload)
		}
	}
}

// WO-95@v3: what an earlier answerer signed about `dirty` is not printed as a fact, and the output says so
func TestAskPrintsNoDirtyOfAnEarlierAnswer(t *testing.T) {
	for name, payload := range map[string]string{
		"clean":   `{"dirty":false,"branch":"main"}`,
		"changed": `{"Dirty":true,"branch":"main"}`,
		"none":    `{"branch":"main"}`,
	} {
		var out bytes.Buffer
		if err := writeAskJSON(&out, askExchange{Answer: model.Envelope{Payload: json.RawMessage(payload)}}); err != nil {
			t.Fatal(err)
		}
		var shown struct {
			DirtyNotStated bool `json:"dirty_not_stated"`
			AnswerRedacted bool `json:"answer_redacted"`
			Answer         struct {
				Payload map[string]any `json:"payload"`
			} `json:"answer"`
		}
		if err := json.Unmarshal(out.Bytes(), &shown); err != nil {
			t.Fatal(err)
		}
		stated := shown.Answer.Payload["dirty"]
		if stated == nil {
			stated = shown.Answer.Payload["Dirty"]
		}
		want := any("not stated")
		if name == "none" {
			want = nil
		}
		if stated != want || shown.DirtyNotStated != (want != nil) || shown.AnswerRedacted != (want != nil) {
			t.Errorf("%s: %s", name, out.String())
		}
	}
}
