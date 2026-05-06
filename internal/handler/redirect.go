package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/winsongr/url-shortener/internal/domain"
	"github.com/winsongr/url-shortener/internal/middleware"
	"github.com/winsongr/url-shortener/internal/service"
)

type RedirectHandler struct {
	svc *service.URLService
	log *zap.Logger
}

func NewRedirectHandler(svc *service.URLService, log *zap.Logger) *RedirectHandler {
	return &RedirectHandler{svc: svc, log: log}
}

func (h *RedirectHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")

	longURL, err := h.svc.Resolve(
		r.Context(),
		code,
		middleware.ExtractIP(r),
		r.Referer(),
		r.UserAgent(),
	)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, domain.ErrExpired):
			writeError(w, http.StatusGone, "this link has expired")
		case errors.Is(err, domain.ErrInactive):
			writeError(w, http.StatusGone, "this link has been deactivated")
		default:
			h.log.Error("resolve error", zap.String("code", code), zap.Error(err))
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
		return
	}

	http.Redirect(w, r, longURL, http.StatusMovedPermanently)
}
