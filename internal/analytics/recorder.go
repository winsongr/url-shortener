package analytics

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/winsongr/url-shortener/internal/domain"
)

const (
	bufferCap  = 10_000
	flushSize  = 100
	flushEvery = time.Second
)

type Recorder struct {
	ch   chan domain.ClickEvent
	repo domain.URLRepository
	log  *zap.Logger
	done chan struct{}
}

func NewRecorder(repo domain.URLRepository, log *zap.Logger) *Recorder {
	r := &Recorder{
		ch:   make(chan domain.ClickEvent, bufferCap),
		repo: repo,
		log:  log,
		done: make(chan struct{}),
	}
	go r.drain()
	return r
}

func (r *Recorder) Record(event domain.ClickEvent) {
	select {
	case r.ch <- event:
	default:
		r.log.Warn("analytics buffer full, dropping event")
	}
}

func (r *Recorder) Shutdown(ctx context.Context) error {
	close(r.ch)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Recorder) drain() {
	defer close(r.done)

	batch := make([]domain.ClickEvent, 0, flushSize)
	ticker := time.NewTicker(flushEvery)
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.repo.RecordClickBatch(ctx, batch); err != nil {
			r.log.Error("failed to flush analytics batch", zap.Error(err), zap.Int("count", len(batch)))
		}
		batch = batch[:0]
	}

	for {
		select {
		case event, ok := <-r.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, event)
			if len(batch) >= flushSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
