package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/tokemon/tokemon/internal/transcripts"
)

// Transcript vault endpoints. These routes only exist when the deployment
// opted in (TOKEMON_ENABLE_TRANSCRIPTS=true with a separate
// TOKEMON_TRANSCRIPTS_DATABASE); when disabled they fail closed with 404
// and the vault file is never opened or created. See
// docs/transcripts-vault.md.

const (
	maxTranscriptSessions = 100
	maxTranscriptMessages = 1000
)

type transcriptBatchRequest struct {
	Sessions []transcripts.Session `json:"sessions"`
	Messages []transcripts.Message `json:"messages"`
}

type transcriptSearchResponse struct {
	Query string                  `json:"query"`
	Hits  []transcripts.SearchHit `json:"hits"`
}

func (s *Server) transcriptsEnabled() bool {
	return s.transcriptStore != nil
}

// requireTranscriptsEnabled fails closed with 404 when the vault is off.
// It runs before auth so a disabled deployment does not even acknowledge
// the routes.
func (s *Server) requireTranscriptsEnabled(w http.ResponseWriter) bool {
	if s.transcriptsEnabled() {
		return true
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	return false
}

func (s *Server) ingestTranscripts(w http.ResponseWriter, r *http.Request) {
	if !s.requireTranscriptsEnabled(w) {
		return
	}
	if !s.ingestAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid ingest token"})
		return
	}
	var request transcriptBatchRequest
	if err := decodeJSONBody(w, r, maxDecompressedBodyBytes, &request); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errBodyTooLarge) || errors.Is(err, errBodyRead) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, map[string]string{"error": "invalid or oversized transcript batch"})
		return
	}
	if len(request.Sessions) > maxTranscriptSessions || len(request.Messages) > maxTranscriptMessages {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transcript batch count is outside the permitted range"})
		return
	}
	if len(request.Sessions) == 0 && len(request.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transcript batch must not be empty"})
		return
	}
	result, err := s.transcriptStore.IngestBatch(r.Context(), transcripts.Batch{
		Sessions: request.Sessions,
		Messages: request.Messages,
	})
	if err != nil {
		if errors.Is(err, transcripts.ErrValidation) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid transcript batch"})
			return
		}
		s.logger.Error("transcript_ingest_failed", "sessions", len(request.Sessions), "messages", len(request.Messages))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not persist transcript batch"})
		return
	}
	s.logger.Info("transcript_ingest_completed", "sessions", result.AcceptedSessions, "messages", result.AcceptedMessages, "duplicates", result.Duplicates, "redactions", result.Redactions)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) searchTranscripts(w http.ResponseWriter, r *http.Request) {
	if !s.requireTranscriptsEnabled(w) {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "q is required"})
		return
	}
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be a positive integer"})
			return
		}
		limit = parsed
	}
	hits, err := s.transcriptStore.Search(r.Context(), query, limit)
	if err != nil {
		if errors.Is(err, transcripts.ErrValidation) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid search query"})
			return
		}
		s.logger.Error("transcript_search_failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not search transcripts"})
		return
	}
	if hits == nil {
		hits = []transcripts.SearchHit{}
	}
	writeJSON(w, http.StatusOK, transcriptSearchResponse{Query: query, Hits: hits})
}

func (s *Server) getTranscriptSession(w http.ResponseWriter, r *http.Request) {
	if !s.requireTranscriptsEnabled(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	detail, err := s.transcriptStore.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, transcripts.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "transcript session not found"})
			return
		}
		s.logger.Error("transcript_session_failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load transcript session"})
		return
	}
	writeJSON(w, http.StatusOK, detail)
}
