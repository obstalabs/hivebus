package runtime

import (
	"errors"
	"net/http"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-23: asks to extend a held lease
type leaseRenewRequest struct {
	WorkerID     string `json:"worker_id"`
	LeaseSeconds int    `json:"lease_seconds,omitempty"`
}

// WO-23: carries the final result that closes the lease
type leaseCompleteRequest struct {
	WorkerID       string         `json:"worker_id"`
	ResultEnvelope model.Envelope `json:"result_envelope"`
}

// WO-25@v3: carries one piece of partial output
type leasePartialRequest struct {
	WorkerID       string         `json:"worker_id"`
	ResultEnvelope model.Envelope `json:"result_envelope"`
}

// WO-23: returns the lease after the change
type leaseResponse struct {
	Status string      `json:"status"`
	Lease  store.Lease `json:"lease"`
}

// WO-23: keeps a long task from being reassigned
// WO-413: the route table supplies the caller.
func (s *server) handleLeaseRenew(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var request leaseRenewRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	leaseDuration := defaultLeaseDuration
	if request.LeaseSeconds != 0 {
		leaseDuration = time.Duration(request.LeaseSeconds) * time.Second
	}

	lease, err := s.store.RenewLease(
		r.Context(), caller,
		r.PathValue("leaseID"),
		request.WorkerID,
		leaseDuration,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrLeaseNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrLeaseExpired), errors.Is(err, store.ErrLeaseFinalized):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrLeaseNotOwned), errors.Is(err, store.ErrNotCallerParticipant):
		writeError(w, http.StatusForbidden, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, leaseResponse{
			Status: "renewed",
			Lease:  lease,
		})
	}
}

// WO-23: records the result and ends the lease
// WO-413: the route table supplies the caller.
func (s *server) handleLeaseComplete(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var request leaseCompleteRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	lease, err := s.store.CompleteLease(
		r.Context(), caller,
		r.PathValue("leaseID"),
		request.WorkerID,
		request.ResultEnvelope,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrLeaseNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrLeaseExpired), errors.Is(err, store.ErrLeaseFinalized),
		errors.Is(err, store.ErrClarificationPending):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrLeaseNotOwned), errors.Is(err, store.ErrNotCallerParticipant):
		writeError(w, http.StatusForbidden, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, leaseResponse{
			Status: "completed",
			Lease:  lease,
		})
	}
}

// WO-25@v3: streams progress from the lease holder
// WO-413: the route table supplies the caller.
func (s *server) handleLeasePartial(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var request leasePartialRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	err := s.store.AppendLeaseResultPart(
		r.Context(), caller,
		r.PathValue("leaseID"),
		request.WorkerID,
		request.ResultEnvelope,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrLeaseNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrLeaseExpired), errors.Is(err, store.ErrLeaseFinalized):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrLeaseNotOwned), errors.Is(err, store.ErrNotCallerParticipant):
		writeError(w, http.StatusForbidden, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "streaming"})
	}
}
