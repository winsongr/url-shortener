package domain

import (
	"context"
	"errors"
	"time"
)

var (
	ErrNotFound     = errors.New("url not found")
	ErrExpired      = errors.New("url has expired")
	ErrInactive     = errors.New("url is inactive")
	ErrDuplicate    = errors.New("short code already exists")
	ErrRateLimited  = errors.New("rate limit exceeded")
)

type URL struct {
	ID          int64
	ShortCode   string
	LongURL     string
	LongURLHash string
	CreatedAt   time.Time
	ExpiresAt   *time.Time
	IsActive    bool
}

func (u *URL) IsExpired() bool {
	return u.ExpiresAt != nil && time.Now().After(*u.ExpiresAt)
}

type ClickEvent struct {
	URLID     int64
	ClickedAt time.Time
	IPHash    string
	Country   string
	Referer   string
	UserAgent string
}

type Stats struct {
	ShortCode   string     `json:"short_code"`
	LongURL     string     `json:"long_url"`
	TotalClicks int64      `json:"total_clicks"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at"`
}

type ShortenRequest struct {
	LongURL   string  `json:"long_url"`
	CustomCode string `json:"custom_code,omitempty"`
	TTLSeconds *int   `json:"ttl_seconds,omitempty"`
}

type ShortenResponse struct {
	ShortCode string `json:"short_code"`
	ShortURL  string `json:"short_url"`
	LongURL   string `json:"long_url"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type URLRepository interface {
	Create(ctx context.Context, u *URL) error
	GetByShortCode(ctx context.Context, code string) (*URL, error)
	GetByHash(ctx context.Context, hash string) (*URL, error)
	Deactivate(ctx context.Context, code string) error
	Stats(ctx context.Context, code string) (*Stats, error)
	RecordClickBatch(ctx context.Context, events []ClickEvent) error
	TopN(ctx context.Context, n int) ([]*URL, error)
}

type URLCache interface {
	Get(ctx context.Context, code string) (*URL, error)
	Set(ctx context.Context, u *URL, ttlSec int) error
	Delete(ctx context.Context, code string) error
}

type BloomFilter interface {
	MightExist(ctx context.Context, code string) (bool, error)
	Add(ctx context.Context, code string) error
}

type AnalyticsRecorder interface {
	Record(event ClickEvent)
	Shutdown(ctx context.Context) error
}

type IDGenerator interface {
	NextID() (int64, error)
}
