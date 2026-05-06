package bloom

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/redis/go-redis/v9"
)

const (
	bitSize    = 10_000_000
	numHashes  = 7
	bitmapKey  = "bloom:urls"
)

// Filter uses a Redis SETBIT/GETBIT bitmap with Kirsch-Mitzenmacher double-hashing.
// False-positive rate ≈ 1% at 10M bits, 7 hash functions, ~1M entries.
type Filter struct {
	client *redis.Client
}

func NewFilter(client *redis.Client) *Filter {
	return &Filter{client: client}
}

func (f *Filter) MightExist(ctx context.Context, code string) (bool, error) {
	pipe := f.client.Pipeline()
	cmds := make([]*redis.IntCmd, numHashes)
	for i, offset := range offsets(code) {
		cmds[i] = pipe.GetBit(ctx, bitmapKey, int64(offset))
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return false, fmt.Errorf("bloom getbit pipeline: %w", err)
	}
	for _, cmd := range cmds {
		if cmd.Val() == 0 {
			return false, nil
		}
	}
	return true, nil
}

func (f *Filter) Add(ctx context.Context, code string) error {
	pipe := f.client.Pipeline()
	for _, offset := range offsets(code) {
		pipe.SetBit(ctx, bitmapKey, int64(offset), 1)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("bloom setbit pipeline: %w", err)
	}
	return nil
}

func offsets(code string) [numHashes]uint64 {
	h := sha256.Sum256([]byte(code))
	h1 := binary.BigEndian.Uint64(h[0:8])
	h2 := binary.BigEndian.Uint64(h[8:16])
	var out [numHashes]uint64
	for i := uint64(0); i < numHashes; i++ {
		out[i] = (h1 + i*h2) % bitSize
	}
	return out
}
