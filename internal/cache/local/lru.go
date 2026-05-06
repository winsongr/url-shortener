package local

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/winsongr/url-shortener/internal/domain"
)

const (
	defaultCapacity = 10_000
	defaultTTL      = 30 * time.Second
)

type entry struct {
	key       string
	url       *domain.URL
	expiresAt time.Time
}

type LRU struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	items    map[string]*list.Element
	order    *list.List
}

func NewLRU(capacity int, ttl time.Duration) *LRU {
	if capacity <= 0 {
		capacity = defaultCapacity
	}
	if ttl <= 0 {
		ttl = defaultTTL
	}
	return &LRU{
		capacity: capacity,
		ttl:      ttl,
		items:    make(map[string]*list.Element, capacity),
		order:    list.New(),
	}
}

func (c *LRU) Get(_ context.Context, code string) (*domain.URL, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[code]
	if !ok {
		return nil, domain.ErrNotFound
	}

	e := el.Value.(*entry)
	if time.Now().After(e.expiresAt) {
		c.evict(el)
		return nil, domain.ErrNotFound
	}

	c.order.MoveToFront(el)
	return e.url, nil
}

func (c *LRU) Set(_ context.Context, u *domain.URL, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[u.ShortCode]; ok {
		c.order.MoveToFront(el)
		el.Value.(*entry).url = u
		el.Value.(*entry).expiresAt = time.Now().Add(c.ttl)
		return nil
	}

	if c.order.Len() >= c.capacity {
		c.evict(c.order.Back())
	}

	e := &entry{key: u.ShortCode, url: u, expiresAt: time.Now().Add(c.ttl)}
	el := c.order.PushFront(e)
	c.items[u.ShortCode] = el
	return nil
}

func (c *LRU) Delete(_ context.Context, code string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[code]; ok {
		c.evict(el)
	}
	return nil
}

func (c *LRU) evict(el *list.Element) {
	if el == nil {
		return
	}
	e := c.order.Remove(el).(*entry)
	delete(c.items, e.key)
}
