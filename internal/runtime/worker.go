package runtime

import (
	"errors"
	"net/http"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-23: a claim lasts five minutes unless stated
const defaultLeaseDuration = 5 * time.Minute

// WO-23: a worker says who it is and what it can do
type workerPollRequest struct {
	WorkerID     string   `json:"worker_id"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// WO-23: names the task to take and for how long
type workerClaimRequest struct {
	WorkerID         string         `json:"worker_id"`
	TaskMessageID    string         `json:"task_message_id"`
	AcceptedEnvelope model.Envelope `json:"accepted_envelope"`
	LeaseSeconds     int            `json:"lease_seconds,omitempty"`
}

// WO-23: a task, an existing lease, or nothing
type workerPollResponse struct {
	Status string            `json:"status"`
	Task   *store.WorkerTask `json:"task,omitempty"`
	Lease  *store.Lease      `json:"lease,omitempty"`
}

// WO-23: returns the new lease
type workerClaimResponse struct {
	Status string      `json:"status"`
	Lease  store.Lease `json:"lease"`
}

// WO-23: workers fetch work without accepting connections
// WO-413@v2: the route table supplies the caller.
func (s *server) handleWorkerPoll(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var request workerPollRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	result, err := s.store.PollTask(r.Context(), caller.ForWorker(s.keys.capabilitiesOf(request.WorkerID)),
		request.WorkerID, request.Capabilities, currentTime())
	switch {
	case errors.Is(err, store.ErrNotCallerParticipant):
		writeError(w, http.StatusForbidden, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, workerPollResponse{
			Status: string(result.Status),
			Task:   result.Task,
			Lease:  result.Lease,
		})
	}
}

// WO-23: accepts a task and opens a lease
// WO-413@v2: the route table supplies the caller.
func (s *server) handleWorkerClaim(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var request workerClaimRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	leaseDuration := defaultLeaseDuration
	if request.LeaseSeconds != 0 {
		leaseDuration = time.Duration(request.LeaseSeconds) * time.Second
	}

	lease, err := s.store.ClaimTask(
		r.Context(), caller.ForWorker(s.keys.capabilitiesOf(request.WorkerID)),
		request.WorkerID,
		request.TaskMessageID,
		request.AcceptedEnvelope,
		leaseDuration,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrNotCallerParticipant):
		writeError(w, http.StatusForbidden, err)
	case errors.Is(err, store.ErrTaskNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrTaskAlreadyClaimed), errors.Is(err, store.ErrTaskCompleted), errors.Is(err, store.ErrWorkerBusy):
		writeError(w, http.StatusConflict, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusAccepted, workerClaimResponse{
			Status: "claimed",
			Lease:  lease,
		})
	}
}
