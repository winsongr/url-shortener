package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/winsongr/url-shortener/internal/domain"
	"github.com/winsongr/url-shortener/internal/shortcode"
	"github.com/winsongr/url-shortener/internal/validate"
)

type URLService struct {
	repo      domain.URLRepository
	l1        domain.URLCache
	l2        domain.URLCache
	bloom     domain.BloomFilter
	analytics domain.AnalyticsRecorder
	gen       domain.IDGenerator
	sf        singleflight.Group
	baseURL   string
	cacheTTL  int
	ipSecret  []byte
	log       *zap.Logger
}

func NewURLService(
	repo domain.URLRepository,
	l1 domain.URLCache,
	l2 domain.URLCache,
	bloom domain.BloomFilter,
	analytics domain.AnalyticsRecorder,
	gen domain.IDGenerator,
	baseURL string,
	cacheTTL int,
	ipSecret string,
	log *zap.Logger,
) *URLService {
	return &URLService{
		repo:      repo,
		l1:        l1,
		l2:        l2,
		bloom:     bloom,
		analytics: analytics,
		gen:       gen,
		baseURL:   baseURL,
		cacheTTL:  cacheTTL,
		ipSecret:  []byte(ipSecret),
		log:       log,
	}
}

func (s *URLService) Shorten(ctx context.Context, req domain.ShortenRequest, remoteIP string) (*domain.ShortenResponse, error) {
	normalized, err := validate.URL(req.LongURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}

	if req.CustomCode != "" {
		if err := validate.Alias(req.CustomCode); err != nil {
			return nil, err
		}
	}

	urlHash := hashURL(normalized)

	existing, err := s.repo.GetByHash(ctx, urlHash)
	if err == nil && existing != nil && !existing.IsExpired() {
		return &domain.ShortenResponse{
			ShortCode: existing.ShortCode,
			ShortURL:  s.baseURL + "/" + existing.ShortCode,
			LongURL:   existing.LongURL,
			ExpiresAt: existing.ExpiresAt,
		}, nil
	}

	id, err := s.gen.NextID()
	if err != nil {
		return nil, fmt.Errorf("generate id: %w", err)
	}

	code := req.CustomCode
	if code == "" {
		code = shortcode.Encode(id)
	}

	u := &domain.URL{
		ID:          id,
		ShortCode:   code,
		LongURL:     normalized,
		LongURLHash: urlHash,
		CreatedAt:   time.Now(),
		IsActive:    true,
	}

	if req.TTLSeconds != nil && *req.TTLSeconds > 0 {
		exp := time.Now().Add(time.Duration(*req.TTLSeconds) * time.Second)
		u.ExpiresAt = &exp
	}

	if err := s.repo.Create(ctx, u); err != nil {
		return nil, fmt.Errorf("create url: %w", err)
	}

	_ = s.l1.Set(ctx, u, s.cacheTTL)
	_ = s.l2.Set(ctx, u, s.cacheTTL)
	_ = s.bloom.Add(ctx, code)

	return &domain.ShortenResponse{
		ShortCode: u.ShortCode,
		ShortURL:  s.baseURL + "/" + u.ShortCode,
		LongURL:   u.LongURL,
		ExpiresAt: u.ExpiresAt,
	}, nil
}

func (s *URLService) Resolve(ctx context.Context, code string, remoteIP, referer, userAgent string) (string, error) {
	exists, err := s.bloom.MightExist(ctx, code)
	if err != nil {
		s.log.Warn("bloom check failed, continuing", zap.Error(err))
	} else if !exists {
		return "", domain.ErrNotFound
	}

	u, err := s.l1.Get(ctx, code)
	if err != nil {
		u, err = s.resolveL2OrDB(ctx, code)
		if err != nil {
			return "", err
		}
		_ = s.l1.Set(ctx, u, s.cacheTTL)
	}

	if !u.IsActive {
		return "", domain.ErrInactive
	}
	if u.IsExpired() {
		return "", domain.ErrExpired
	}

	s.analytics.Record(domain.ClickEvent{
		URLID:     u.ID,
		ClickedAt: time.Now(),
		IPHash:    s.hashIP(remoteIP),
		Referer:   referer,
		UserAgent: userAgent,
	})

	return u.LongURL, nil
}

func (s *URLService) resolveL2OrDB(ctx context.Context, code string) (*domain.URL, error) {
	v, err, _ := s.sf.Do(code, func() (any, error) {
		u, err := s.l2.Get(ctx, code)
		if err == nil {
			return u, nil
		}
		if !errors.Is(err, domain.ErrNotFound) {
			s.log.Warn("redis get failed, falling back to db", zap.Error(err))
		}

		u, err = s.repo.GetByShortCode(ctx, code)
		if err != nil {
			return nil, err
		}
		_ = s.l2.Set(ctx, u, s.cacheTTL)
		return u, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*domain.URL), nil
}

func (s *URLService) Delete(ctx context.Context, code string) error {
	if err := s.repo.Deactivate(ctx, code); err != nil {
		return err
	}
	_ = s.l1.Delete(ctx, code)
	_ = s.l2.Delete(ctx, code)
	return nil
}

func (s *URLService) Stats(ctx context.Context, code string) (*domain.Stats, error) {
	return s.repo.Stats(ctx, code)
}

func (s *URLService) WarmCache(ctx context.Context, n int) {
	urls, err := s.repo.TopN(ctx, n)
	if err != nil {
		s.log.Warn("cache warming failed", zap.Error(err))
		return
	}
	for _, u := range urls {
		_ = s.l1.Set(ctx, u, s.cacheTTL)
		_ = s.l2.Set(ctx, u, s.cacheTTL)
		_ = s.bloom.Add(ctx, u.ShortCode)
	}
	s.log.Info("cache warmed", zap.Int("count", len(urls)))
}

func hashURL(url string) string {
	h := sha256.Sum256([]byte(url))
	return hex.EncodeToString(h[:])
}

func (s *URLService) hashIP(ip string) string {
	mac := hmac.New(sha256.New, s.ipSecret)
	mac.Write([]byte(ip))
	return hex.EncodeToString(mac.Sum(nil))
}
