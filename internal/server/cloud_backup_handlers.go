package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/cloudbackup"
)

// handleCloudBackupStatus GET /api/v1/system/cloud-backup
//
// Returns the current cloud backup configuration (with secrets masked),
// execution status, and restic availability. Owner / OwnerDeputy only.
func (s *Server) handleCloudBackupStatus(w http.ResponseWriter, r *http.Request) {
	if !auth.FromContext(r.Context()).HasOwnerAuthority() {
		writeError(w, http.StatusForbidden, "forbidden",
			"cloud backup settings require Owner or OwnerDeputy authority")
		return
	}
	if s.cloudBackup == nil {
		writeError(w, http.StatusNotImplemented, "unsupported",
			"cloud backup is not enabled in this run mode")
		return
	}
	view, err := s.cloudBackup.Status(r.Context())
	if err != nil {
		s.logger.Error("cloudbackup: get status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, view)
}

// handleCloudBackupUpdate PUT /api/v1/system/cloud-backup
//
// Updates cloud backup settings and/or sealed secrets. Secret fields omitted,
// empty, or equal to the mask placeholder leave existing values untouched.
// Owner / OwnerDeputy only.
func (s *Server) handleCloudBackupUpdate(w http.ResponseWriter, r *http.Request) {
	if !auth.FromContext(r.Context()).HasOwnerAuthority() {
		writeError(w, http.StatusForbidden, "forbidden",
			"cloud backup settings require Owner or OwnerDeputy authority")
		return
	}
	if s.cloudBackup == nil {
		writeError(w, http.StatusNotImplemented, "unsupported",
			"cloud backup is not enabled in this run mode")
		return
	}

	var req cloudbackup.UpdateRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 32*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad_request", "unexpected trailing JSON data")
		return
	}

	view, err := s.cloudBackup.UpdateConfig(r.Context(), req)
	if err != nil {
		if errors.Is(err, cloudbackup.ErrValidation) {
			writeError(w, http.StatusBadRequest, "validation_error", err.Error())
			return
		}
		s.logger.Error("cloudbackup: update config failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, view)
}

// handleCloudBackupRun POST /api/v1/system/cloud-backup/run
//
// Starts an asynchronous cloud backup run (202 Accepted). Single-flight:
// returns 409 Conflict if a backup is already running. Owner / OwnerDeputy only.
func (s *Server) handleCloudBackupRun(w http.ResponseWriter, r *http.Request) {
	if !auth.FromContext(r.Context()).HasOwnerAuthority() {
		writeError(w, http.StatusForbidden, "forbidden",
			"cloud backup execution requires Owner or OwnerDeputy authority")
		return
	}
	if s.cloudBackup == nil {
		writeError(w, http.StatusNotImplemented, "unsupported",
			"cloud backup is not enabled in this run mode")
		return
	}

	if err := s.cloudBackup.TriggerAsync(); err != nil {
		switch {
		case errors.Is(err, cloudbackup.ErrAlreadyRunning):
			writeError(w, http.StatusConflict, "already_running", "a cloud backup is already in progress")
		case errors.Is(err, cloudbackup.ErrNotConfigured):
			writeError(w, http.StatusBadRequest, "not_configured", err.Error())
		case errors.Is(err, cloudbackup.ErrResticUnavailable):
			writeError(w, http.StatusServiceUnavailable, "restic_unavailable", err.Error())
		default:
			s.logger.Error("cloudbackup: trigger run failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return
	}
	writeJSONResponse(w, http.StatusAccepted, map[string]any{
		"status":  "started",
		"running": true,
	})
}
