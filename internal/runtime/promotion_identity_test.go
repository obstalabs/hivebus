package runtime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-73@v6: the title the fake tracker gives every order
const identityTestTitle = "Resolve: Clawbot smoke lane is unstable"

// WO-73@v6: a tracker that records each idempotency key it is sent
type keyRecordingTracker struct {
	mu   sync.Mutex
	keys []string
	fail bool
}

// WO-73@v6: answers with a new order id per request, or loses the answer
func (k *keyRecordingTracker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body workledgerCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = append(k.keys, body.IdempotencyKey)
	if k.fail {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"wo": WorkOrderRef{Project: body.Project, ID: 200 + len(k.keys), Title: identityTestTitle},
	})
}

// WO-73@v6: makes the tracker lose its answers
func (k *keyRecordingTracker) loseAnswers() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.fail = true
}

// WO-73@v6: the keys sent so far
func (k *keyRecordingTracker) seen() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.keys)
}

// WO-73@v6: what one promotion identity test works with
type identityFixture struct {
	st       *store.Store
	handler  http.Handler
	tracker  *keyRecordingTracker
	threadID string
}

// WO-73@v6: a handler over the real HTTP bridge and a seeded thread
func newIdentityFixture(t *testing.T) identityFixture {
	t.Helper()

	tracker := &keyRecordingTracker{}
	server := httptest.NewServer(tracker)
	t.Cleanup(server.Close)
	bridge, err := NewWorkledgerHTTPBridge(server.URL, "test-key")
	if err != nil {
		t.Fatalf("NewWorkledgerHTTPBridge() error = %v", err)
	}

	st := openTestStore(t)
	thread := sampleThread()
	thread.Status = model.ThreadStatusInvestigating
	mustSeedThread(t, st, thread)

	return identityFixture{
		st:       st,
		handler:  NewHandlerWithOptions(st, openTestArtifactStore(t), mustTestKeyStore(t), HandlerOptions{WorkOrders: bridge}),
		tracker:  tracker,
		threadID: thread.ThreadID,
	}
}

// WO-73@v6: posts one promotion and returns its status
func (f identityFixture) promote(t *testing.T, request promoteThreadRequest) (int, string) {
	t.Helper()

	status, _, raw := postPromoteForRetryTest(t, f.handler, f.threadID, marshalJSON(t, request))
	return status, raw
}

// WO-73@v6: the same diagnosis keeps its key, a different one gets another
func TestPromotionKeyFollowsTheDiagnosis(t *testing.T) {
	f := newIdentityFixture(t)
	first := validPromoteThreadRequestForRetryTest()
	other := validPromoteThreadRequestForRetryTest()
	// Same problem text: only the whole payload tells these two apart.
	other.Diagnosis.ProposedRemediation = []string{"Replace the smoke VM."}

	f.tracker.loseAnswers()
	for _, request := range []promoteThreadRequest{first, first, other} {
		if status, raw := f.promote(t, request); status != http.StatusBadGateway {
			t.Fatalf("promote status = %d, body = %s", status, raw)
		}
	}

	keys := f.tracker.seen()
	if len(keys) != 3 {
		t.Fatalf("tracker saw keys %v, want three", keys)
	}
	if keys[0] != keys[1] {
		t.Fatalf("exact retry changed the key: %q then %q", keys[0], keys[1])
	}
	if keys[0] == keys[2] {
		t.Fatalf("different diagnoses share the key %q", keys[0])
	}
	// SHA-256 of the first diagnosis as JSON, computed outside the production code.
	want := "hivebus:neurorouter-pro:thr_123:sha256:5f25404af1cda541fcb120b4182fce5ab00026edd64d8c8c053cca1657bf2bc7"
	if keys[0] != want {
		t.Fatalf("key = %q, want %q", keys[0], want)
	}
}

// WO-73@v6: a finished promotion refuses a different diagnosis before the tracker is called
func TestPromoteThreadRefusesADifferentDiagnosisAfterSuccess(t *testing.T) {
	for name, change := range map[string]func(*promoteThreadRequest){
		"problem":      func(r *promoteThreadRequest) { r.Diagnosis.Problem = "A different root cause." },
		"remediation":  func(r *promoteThreadRequest) { r.Diagnosis.ProposedRemediation = []string{"Replace the VM."} },
		"sync targets": func(r *promoteThreadRequest) { r.OptionalSyncTargets = []string{"hiveram.com"} },
		"unverified":   func(r *promoteThreadRequest) { r.Diagnosis.Verified = false },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t)
			first := validPromoteThreadRequestForRetryTest()
			if status, raw := f.promote(t, first); status != http.StatusCreated {
				t.Fatalf("first promote status = %d, body = %s", status, raw)
			}

			second := validPromoteThreadRequestForRetryTest()
			change(&second)
			if status, raw := f.promote(t, second); status != http.StatusConflict {
				t.Fatalf("second promote status = %d, want 409, body = %s", status, raw)
			}

			if calls := len(f.tracker.seen()); calls != 1 {
				t.Fatalf("tracker was called %d times, want 1", calls)
			}
			snapshot, err := f.st.LoadThread(t.Context(), f.threadID)
			if err != nil {
				t.Fatalf("LoadThread() error = %v", err)
			}
			if len(snapshot.PendingPromotions) != 0 || len(snapshot.Envelopes) != 2 {
				t.Fatalf("refusal wrote state: %d pending, %d envelopes", len(snapshot.PendingPromotions), len(snapshot.Envelopes))
			}

			if status, raw := f.promote(t, first); status != http.StatusOK {
				t.Fatalf("exact retry status = %d, body = %s", status, raw)
			}
		})
	}
}

// WO-73@v6: a receipt for one project does not block another
func TestPromoteThreadToAnotherProjectStillWorks(t *testing.T) {
	f := newIdentityFixture(t)
	first := validPromoteThreadRequestForRetryTest()
	second := validPromoteThreadRequestForRetryTest()
	second.WorkledgerProject = "hivebus"

	for _, request := range []promoteThreadRequest{first, second} {
		if status, raw := f.promote(t, request); status != http.StatusCreated {
			t.Fatalf("promote to %s status = %d, body = %s", request.WorkledgerProject, status, raw)
		}
	}
}
