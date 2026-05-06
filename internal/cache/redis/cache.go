package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/winsongr/url-shortener/internal/domain"
)

const keyPrefix = "url:"

type Cache struct {
	client *redis.Client
}

func NewCache(client *redis.Client) *Cache {
	return &Cache{client: client}
}

func (c *Cache) Get(ctx context.Context, code string) (*domain.URL, error) {
	data, err := c.client.Get(ctx, keyPrefix+code).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("redis get: %w", err)
	}

	var u domain.URL
	if err := json.Unmarshal(data, &u); err != nil {
		return nil, fmt.Errorf("unmarshal url: %w", err)
	}
	return &u, nil
}

func (c *Cache) Set(ctx context.Context, u *domain.URL, ttlSec int) error {
	data, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("marshal url: %w", err)
	}
	ttl := time.Duration(ttlSec) * time.Second
	if err := c.client.Set(ctx, keyPrefix+u.ShortCode, data, ttl).Err(); err != nil {
		return fmt.Errorf("redis set: %w", err)
	}
	return nil
}

func (c *Cache) Delete(ctx context.Context, code string) error {
	if err := c.client.Del(ctx, keyPrefix+code).Err(); err != nil {
		return fmt.Errorf("redis del: %w", err)
	}
	return nil
}
