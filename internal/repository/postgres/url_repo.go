package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/winsongr/url-shortener/internal/domain"
)

type URLRepo struct {
	db *pgxpool.Pool
}

func NewURLRepo(db *pgxpool.Pool) *URLRepo {
	return &URLRepo{db: db}
}

func (r *URLRepo) Create(ctx context.Context, u *domain.URL) error {
	_, err := r.db.Exec(ctx, `
		INSERT INTO urls (id, short_code, long_url, long_url_hash, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, u.ID, u.ShortCode, u.LongURL, u.LongURLHash, u.ExpiresAt)
	if err != nil {
		return fmt.Errorf("insert url: %w", err)
	}
	return nil
}

func (r *URLRepo) GetByShortCode(ctx context.Context, code string) (*domain.URL, error) {
	row := r.db.QueryRow(ctx, `
		SELECT id, short_code, long_url, long_url_hash, created_at, expires_at, is_active
		FROM urls WHERE short_code = $1
	`, code)
	return scanURL(row)
}

func (r *URLRepo) GetByHash(ctx context.Context, hash string) (*domain.URL, error) {
	row := r.db.QueryRow(ctx, `
		SELECT id, short_code, long_url, long_url_hash, created_at, expires_at, is_active
		FROM urls WHERE long_url_hash = $1 AND is_active = TRUE
		ORDER BY created_at DESC LIMIT 1
	`, hash)
	return scanURL(row)
}


func (r *URLRepo) Deactivate(ctx context.Context, code string) error {
	tag, err := r.db.Exec(ctx, `UPDATE urls SET is_active = FALSE WHERE short_code = $1`, code)
	if err != nil {
		return fmt.Errorf("deactivate url: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *URLRepo) Stats(ctx context.Context, code string) (*domain.Stats, error) {
	row := r.db.QueryRow(ctx, `
		SELECT u.short_code, u.long_url, u.created_at, u.expires_at,
		       COUNT(c.id) AS total_clicks
		FROM urls u
		LEFT JOIN click_events c ON c.url_id = u.id
		WHERE u.short_code = $1
		GROUP BY u.short_code, u.long_url, u.created_at, u.expires_at
	`, code)

	var s domain.Stats
	if err := row.Scan(&s.ShortCode, &s.LongURL, &s.CreatedAt, &s.ExpiresAt, &s.TotalClicks); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("stats query: %w", err)
	}
	return &s, nil
}

func (r *URLRepo) RecordClickBatch(ctx context.Context, events []domain.ClickEvent) error {
	if len(events) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, e := range events {
		batch.Queue(`
			INSERT INTO click_events (url_id, clicked_at, ip_hash, country, referer, user_agent)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, e.URLID, e.ClickedAt, e.IPHash, e.Country, e.Referer, e.UserAgent)
	}
	results := r.db.SendBatch(ctx, batch)
	defer results.Close()

	for range events {
		if _, err := results.Exec(); err != nil {
			return fmt.Errorf("batch insert click_event: %w", err)
		}
	}
	return nil
}

func (r *URLRepo) TopN(ctx context.Context, n int) ([]*domain.URL, error) {
	rows, err := r.db.Query(ctx, `
		SELECT u.id, u.short_code, u.long_url, u.long_url_hash, u.created_at, u.expires_at, u.is_active
		FROM urls u
		JOIN (
			SELECT url_id, COUNT(*) AS cnt
			FROM click_events
			WHERE clicked_at > NOW() - INTERVAL '7 days'
			GROUP BY url_id
			ORDER BY cnt DESC
			LIMIT $1
		) hot ON hot.url_id = u.id
		WHERE u.is_active = TRUE
	`, n)
	if err != nil {
		return nil, fmt.Errorf("top-n query: %w", err)
	}
	defer rows.Close()

	var urls []*domain.URL
	for rows.Next() {
		u := &domain.URL{}
		if err := rows.Scan(&u.ID, &u.ShortCode, &u.LongURL, &u.LongURLHash,
			&u.CreatedAt, &u.ExpiresAt, &u.IsActive); err != nil {
			return nil, fmt.Errorf("scan top-n row: %w", err)
		}
		urls = append(urls, u)
	}
	return urls, rows.Err()
}

func scanURL(row pgx.Row) (*domain.URL, error) {
	u := &domain.URL{}
	err := row.Scan(&u.ID, &u.ShortCode, &u.LongURL, &u.LongURLHash,
		&u.CreatedAt, &u.ExpiresAt, &u.IsActive)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("scan url: %w", err)
	}
	return u, nil
}
