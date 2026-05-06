package shortcode

import (
	"fmt"
	"sync"
	"time"
)

const (
	epoch         = int64(1704067200000) // 2024-01-01 00:00:00 UTC in ms
	workerBits    = 10
	sequenceBits  = 12
	maxWorkerID   = (1 << workerBits) - 1
	maxSequence   = (1 << sequenceBits) - 1
	workerShift   = sequenceBits
	timestampShift = workerBits + sequenceBits
)

type Snowflake struct {
	mu        sync.Mutex
	workerID  int64
	sequence  int64
	lastMS    int64
}

func NewSnowflake(workerID int64) (*Snowflake, error) {
	if workerID < 0 || workerID > maxWorkerID {
		return nil, fmt.Errorf("worker id must be in [0, %d], got %d", maxWorkerID, workerID)
	}
	return &Snowflake{workerID: workerID}, nil
}

func (s *Snowflake) NextID() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := currentMS()

	if now < s.lastMS {
		return 0, fmt.Errorf("clock moved backwards by %d ms", s.lastMS-now)
	}

	if now == s.lastMS {
		s.sequence = (s.sequence + 1) & maxSequence
		if s.sequence == 0 {
			for now <= s.lastMS {
				now = currentMS()
			}
		}
	} else {
		s.sequence = 0
	}

	s.lastMS = now

	id := ((now - epoch) << timestampShift) |
		(s.workerID << workerShift) |
		s.sequence
	return id, nil
}

func currentMS() int64 {
	return time.Now().UnixMilli()
}
