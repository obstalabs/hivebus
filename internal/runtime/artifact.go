package runtime

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	artifactstore "github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-24: artifact name, type and body as uploaded
type putArtifactRequest struct {
	ArtifactID  string `json:"artifact_id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	ContentType string `json:"content_type,omitempty"`
	BodyBase64  string `json:"body_base64"`
	Redacted    bool   `json:"redacted"`
}

// WO-24: returns the stored manifest
type putArtifactResponse struct {
	Status   string                 `json:"status"`
	ThreadID string                 `json:"thread_id"`
	Artifact model.Artifact         `json:"artifact"`
	Manifest artifactstore.Manifest `json:"manifest"`
}

// WO-24: manifest and body returned together
type getArtifactResponse struct {
	Manifest   artifactstore.Manifest `json:"manifest"`
	BodyBase64 string                 `json:"body_base64"`
}

// WO-24: stores the body and records it as thread evidence
// WO-413@v2: the route table supplies the caller.
func (s *server) handlePutArtifact(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	if s.artifacts == nil {
		writeError(w, http.StatusInternalServerError, errors.New("artifact store is not configured"))
		return
	}

	threadID := r.PathValue("threadID")
	// WO-423@v3: the caller and its task, before the thread is read and before a byte is written.
	caller, err := s.store.MayAddArtifact(r.Context(), caller, threadID, currentTime())
	if err != nil {
		writeUploadRefusal(w, err)
		return
	}
	if _, err := s.store.LoadThread(r.Context(), threadID); err != nil {
		switch {
		case errors.Is(err, store.ErrThreadNotFound):
			writeError(w, http.StatusNotFound, err)
		default:
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}

	var request putArtifactRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	body, err := decodeArtifactBody(request.BodyBase64)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	// WO-423@v3: again, right before the bytes are written: reading the body may have outlasted the lease.
	if _, err := s.store.MayAddArtifact(r.Context(), caller, threadID, currentTime()); err != nil {
		writeUploadRefusal(w, err)
		return
	}

	manifest, err := s.artifacts.Put(r.Context(), artifactstore.PutInput{
		ContentType: request.ContentType,
		Body:        body,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	artifact := model.Artifact{
		ArtifactID:  strings.TrimSpace(request.ArtifactID),
		Name:        strings.TrimSpace(request.Name),
		Kind:        strings.TrimSpace(request.Kind),
		URI:         artifactstore.URIForDigest(manifest.SHA256),
		SHA256:      manifest.SHA256,
		SizeBytes:   manifest.SizeBytes,
		ContentType: manifest.ContentType,
		Redacted:    request.Redacted,
	}

	err = s.store.AppendArtifact(r.Context(), caller, threadID, artifact, currentTime().UTC().Format(time.RFC3339Nano))
	switch {
	case errors.Is(err, store.ErrThreadNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrDuplicateArtifactID):
		writeError(w, http.StatusConflict, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusCreated, putArtifactResponse{
			Status:   "stored",
			ThreadID: threadID,
			Artifact: artifact,
			Manifest: manifest,
		})
	}
}

// WO-423@v3: a worker without the lease is told what an unknown thread is told.
func writeUploadRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrThreadNotFound) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}

// WO-423@v3: a digest the caller may not read is told what an unknown one is told.
func writeReadRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, os.ErrNotExist)
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}

// WO-24: serves a recorded artifact back
// WO-413@v2: the route table supplies the caller.
func (s *server) handleGetArtifact(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	if s.artifacts == nil {
		writeError(w, http.StatusInternalServerError, errors.New("artifact store is not configured"))
		return
	}

	digest := r.PathValue("sha256")
	// WO-423@v3: a well formed digest is looked up only for a caller who may read it; a malformed one is
	// refused by the blob store, the same for everyone.
	// WO-435: what the reader is told of the file comes from the record that admits them.
	contentType := ""
	if model.IsSHA256Hex(digest) {
		var err error
		if contentType, err = s.store.MayReadArtifact(r.Context(), caller, digest, currentTime()); err != nil {
			writeReadRefusal(w, err)
			return
		}
	}

	manifest, body, err := s.artifacts.Get(r.Context(), digest)
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		manifest.ContentType = contentType
		if manifest.ContentType == "" {
			manifest.ContentType = model.DefaultContentType(body)
		}
		var reply bytes.Buffer
		if err := encodeJSON(&reply, getArtifactResponse{
			Manifest:   manifest,
			BodyBase64: base64.StdEncoding.EncodeToString(body),
		}); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		// WO-423@v3: asked again as the last thing before the first byte is sent, since reading and encoding the
		// file take time. A lease is judged when a check starts, and what the check admits may finish: it ends
		// by the clock, so no check can be atomic with the bytes that follow it.
		if _, err := s.store.MayReadArtifact(r.Context(), caller, digest, currentTime()); err != nil {
			writeReadRefusal(w, err)
			return
		}
		writeJSONBytes(w, http.StatusOK, reply.Bytes())
	}
}

// WO-24: bodies travel as base64 and may not be empty
func decodeArtifactBody(bodyBase64 string) ([]byte, error) {
	if strings.TrimSpace(bodyBase64) == "" {
		return nil, errors.New("body_base64 is required")
	}

	body, err := base64.StdEncoding.DecodeString(bodyBase64)
	if err != nil {
		return nil, errors.New("body_base64 must be valid base64")
	}

	return body, nil
}
