package runtime

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-73@v6: the receipt a real promotion left in the store
func storedReceipt(t *testing.T) (store.ThreadSnapshot, int) {
	t.Helper()

	f := newIdentityFixture(t)
	if status, raw := f.promote(t, validPromoteThreadRequestForRetryTest()); status != http.StatusCreated {
		t.Fatalf("promote status = %d, body = %s", status, raw)
	}
	snapshot, err := f.st.LoadThread(t.Context(), f.threadID)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	for i, envelope := range snapshot.Envelopes {
		if envelope.Type == model.MessageTypeWorkOrderCreate {
			return snapshot, i
		}
	}
	t.Fatal("no receipt was stored")
	return snapshot, 0
}

// WO-73@v6: only the exact bytes Hivebus writes for another project let a promotion through
func TestHasPromotionReceiptFailsClosed(t *testing.T) {
	snapshot, at := storedReceipt(t)
	bound := string(snapshot.Envelopes[at].Payload)
	threadID := snapshot.Thread.ThreadID

	var fields map[string]any
	if err := json.Unmarshal([]byte(bound), &fields); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	// Marshals a changed copy the way the writer does: a map, so sorted and compact.
	encode := func(change func(map[string]any)) string {
		changed := map[string]any{}
		for key, value := range fields {
			changed[key] = value
		}
		change(changed)
		payload, err := json.Marshal(changed)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		return string(payload)
	}
	set := func(key string, value any) string { return encode(func(m map[string]any) { m[key] = value }) }
	drop := func(keys ...string) string {
		return encode(func(m map[string]any) {
			for _, key := range keys {
				delete(m, key)
			}
		})
	}
	// The shape written before the binding fields existed (WO-74).
	older := drop("diagnosis_message_id", "diagnosis_payload_sha256")
	appended := func(field string) string { return strings.TrimSuffix(bound, "}") + "," + field + "}" }
	digest := fields["diagnosis_payload_sha256"].(string)

	for name, tc := range map[string]struct {
		payload string
		asks    string
		exists  bool
	}{
		"stored receipt, another project": {bound, "mine", false},
		"older shape, another project":    {older, "mine", false},
		"escaped title":                   {set("work_order_title", "a <b> & c"), "mine", false},
		"same project":                    {bound, "neurorouter-pro", true},
		"repeated field":                  {appended(`"workledger_project":"other"`), "mine", true},
		"case-folded field":               {appended("\"\u017fource_thread_id\":\"" + threadID + "\""), "mine", true},
		"extra field":                     {appended(`"zz":1`), "mine", true},
		"reordered field":                 {`{"work_order_id":201,` + strings.Replace(bound[1:], `,"work_order_id":201`, "", 1), "mine", true},
		"trailing object":                 {bound + " {}", "mine", true},
		"trailing space":                  {bound + " ", "mine", true},
		"missing sync targets":            {drop("optional_sync_targets"), "mine", true},
		"not json":                        {"{", "mine", true},
		"not an object":                   {"null", "mine", true},
		"short digest":                    {set("diagnosis_payload_sha256", "sha256:1"), "mine", true},
		"upper-case digest":               {set("diagnosis_payload_sha256", "sha256:"+strings.ToUpper(digest[7:])), "mine", true},
		"other message id":                {set("diagnosis_message_id", "msg_1"), "mine", true},
		"only the message id":             {drop("diagnosis_payload_sha256"), "mine", true},
		"only the digest":                 {drop("diagnosis_message_id"), "mine", true},
		"empty binding":                   {encode(func(m map[string]any) { m["diagnosis_message_id"], m["diagnosis_payload_sha256"] = "", "" }), "mine", true},
		"no tracker":                      {set("tracking_system", ""), "mine", true},
		"another thread":                  {set("source_thread_id", "thr_2"), "mine", true},
		"no work order":                   {set("work_order_id", 0), "mine", true},
		"no title":                        {set("work_order_title", " "), "mine", true},
		"unknown confidence":              {set("confidence", "certain"), "mine", true},
		"no evidence":                     {set("evidence_ids", []string{}), "mine", true},
		"blank evidence":                  {set("evidence_ids", []string{" "}), "mine", true},
		"no project":                      {set("workledger_project", " "), "mine", true},
	} {
		changed := snapshot.Envelopes[at]
		changed.Payload = json.RawMessage(tc.payload)
		one := store.ThreadSnapshot{Envelopes: []model.Envelope{changed}}
		if got := hasPromotionReceipt(one, threadID, tc.asks); got != tc.exists {
			t.Errorf("%s: hasPromotionReceipt() = %v, want %v", name, got, tc.exists)
		}
	}
}

// WO-73@v6: an attempt that did not pass is not a finished promotion
func TestHasPromotionReceiptIgnoresAFailedAttempt(t *testing.T) {
	snapshot, at := storedReceipt(t)
	snapshot.Envelopes[at].Trace.PromotionStatus = model.PromotionStatusFailed
	if hasPromotionReceipt(snapshot, snapshot.Thread.ThreadID, "neurorouter-pro") {
		t.Fatal("a failed attempt counted as a receipt")
	}
}
