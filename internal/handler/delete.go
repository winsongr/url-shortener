package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/winsongr/url-shortener/internal/domain"
	"github.com/winsongr/url-shortener/internal/service"
)

type DeleteHandler struct {
	svc *service.URLService
	log *zap.Logger
}

func NewDeleteHandler(svc *service.URLService, log *zap.Logger) *DeleteHandler {
	return &DeleteHandler{svc: svc, log: log}
}

func (h *DeleteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")

	if err := h.svc.Delete(r.Context(), code); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		h.log.Error("delete error", zap.String("code", code), zap.Error(err))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
