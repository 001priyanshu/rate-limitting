package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"ratelimit-service/internal/middleware"
	"ratelimit-service/internal/queue"
	"ratelimit-service/internal/service"
)

type Handler struct {
	svc    *service.RequestService
	logger *slog.Logger
}

func NewHandler(svc *service.RequestService, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, logger: logger}
}

// Submit handles POST /request. The rate limit middleware has already passed;
// here we only parse, validate, and hand off to the async writer.
func (h *Handler) Submit(w http.ResponseWriter, r *http.Request) {
	var req SubmitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid json: " + err.Error()})
		return
	}
	if req.UserID == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "user_id is required"})
		return
	}
	if len(req.Payload) == 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "payload is required"})
		return
	}

	// Belt-and-braces: middleware already resolved user id, but guard against
	// a mismatch between the body we just decoded and the one it saw.
	if mwID, ok := middleware.UserIDFromContext(r.Context()); ok && mwID != req.UserID {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "user_id mismatch between body and rate-limit check"})
		return
	}

	if err := h.svc.Submit(r.Context(), req.UserID, req.Payload); err != nil {
		switch {
		case errors.Is(err, queue.ErrQueueFull):
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "server busy, retry later"})
		case errors.Is(err, queue.ErrWriterClosed):
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "server shutting down"})
		default:
			h.logger.Error("submit failed", "err", err, "user_id", req.UserID)
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		}
		return
	}
	writeJSON(w, http.StatusAccepted, SubmitResponse{Status: "accepted"})
}

// Stats handles GET /stats?user_id=...
func (h *Handler) Stats(w http.ResponseWriter, r *http.Request) {
	userID, ok := middleware.UserIDFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "user_id is required"})
		return
	}

	stats, err := h.svc.GetStats(r.Context(), userID)
	if err != nil {
		h.logger.Error("stats failed", "err", err, "user_id", userID)
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// Health is a liveness probe (no dependencies checked).
func (h *Handler) Health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
