package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"go.uber.org/zap"

	"github.com/winsongr/url-shortener/internal/domain"
	"github.com/winsongr/url-shortener/internal/middleware"
	"github.com/winsongr/url-shortener/internal/service"
)

type ShortenHandler struct {
	svc *service.URLService
	log *zap.Logger
}

func NewShortenHandler(svc *service.URLService, log *zap.Logger) *ShortenHandler {
	return &ShortenHandler{svc: svc, log: log}
}

func (h *ShortenHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req domain.ShortenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LongURL == "" {
		writeError(w, http.StatusBadRequest, "long_url is required")
		return
	}

	resp, err := h.svc.Shorten(r.Context(), req, middleware.ExtractIP(r))
	if err != nil {
		var status int
		switch {
		case errors.Is(err, domain.ErrDuplicate):
			status = http.StatusConflict
		default:
			h.log.Warn("shorten error", zap.Error(err))
			status = http.StatusUnprocessableEntity
		}
		writeError(w, status, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(resp)
}
