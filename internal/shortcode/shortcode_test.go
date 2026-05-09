package shortcode_test

import (
	"testing"

	"github.com/winsongr/url-shortener/internal/shortcode"
)

func TestEncode_length(t *testing.T) {
	for _, id := range []int64{0, 1, 1000, 1 << 32, 1 << 40} {
		if got := shortcode.Encode(id); len(got) != 7 {
			t.Errorf("Encode(%d) = %q, want 7 chars", id, got)
		}
	}
}

func TestEncode_alphabet(t *testing.T) {
	const alpha = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	valid := make(map[byte]bool, len(alpha))
	for i := range len(alpha) {
		valid[alpha[i]] = true
	}
	for _, b := range []byte(shortcode.Encode(123456789)) {
		if !valid[b] {
			t.Errorf("Encode produced character %q outside Base62 alphabet", b)
		}
	}
}

func TestEncode_distinct(t *testing.T) {
	seen := make(map[string]bool, 10_000)
	for i := range int64(10_000) {
		code := shortcode.Encode(i)
		if seen[code] {
			t.Errorf("collision: Encode(%d) = %q already seen", i, code)
		}
		seen[code] = true
	}
}

func TestSnowflake_monotonic(t *testing.T) {
	sf, err := shortcode.NewSnowflake(1)
	if err != nil {
		t.Fatalf("NewSnowflake: %v", err)
	}
	prev := int64(0)
	for range 1000 {
		id, err := sf.NextID()
		if err != nil {
			t.Fatalf("NextID: %v", err)
		}
		if id <= prev {
			t.Errorf("ID %d is not greater than previous %d", id, prev)
		}
		prev = id
	}
}

func TestSnowflake_unique(t *testing.T) {
	sf, err := shortcode.NewSnowflake(2)
	if err != nil {
		t.Fatalf("NewSnowflake: %v", err)
	}
	seen := make(map[int64]bool, 10_000)
	for i := range 10_000 {
		id, err := sf.NextID()
		if err != nil {
			t.Fatalf("NextID at %d: %v", i, err)
		}
		if seen[id] {
			t.Errorf("duplicate ID %d at iteration %d", id, i)
		}
		seen[id] = true
	}
}

func TestSnowflake_invalidWorker(t *testing.T) {
	if _, err := shortcode.NewSnowflake(-1); err == nil {
		t.Error("expected error for negative worker ID")
	}
	if _, err := shortcode.NewSnowflake(1024); err == nil {
		t.Error("expected error for worker ID above max (1023)")
	}
}
