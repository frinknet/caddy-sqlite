package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

type BatchConfig struct {
	Size    int
	Timeout time.Duration

	// CommitTimeout bounds one batch's transaction. Zero means no bound.
	// It is the per-schema `timeout` knob: without it a single hung
	// statement blocks every later write to that schema.
	CommitTimeout time.Duration
}

// Defaults applied when a BatchConfig leaves a field zero. The timeout is kept
// short so a lone writer does not wait out a window it gets nothing from: a
// batch groups writes that are already queued, and at 1ms a busy endpoint still
// gathers a full batch while an idle one answers immediately.
const (
	defaultBatchSize    = 128
	defaultBatchTimeout = time.Millisecond
)

type BatchResult struct {
	Rows     []map[string]any
	HasRows  bool
	Affected int64
}

type batchReq struct {
	sqlText string
	args    []any
	returns bool
	reply   chan batchReply
}

type batchReply struct {
	res BatchResult
	err error
}

type Batcher struct {
	db      *sql.DB
	gen     *atomic.Uint64
	size    int
	timeout time.Duration
	commit  time.Duration
	ch      chan *batchReq
	done    chan struct{}
	mu      sync.RWMutex
	closed  bool
}

func NewBatcher(db *sql.DB, gen *atomic.Uint64, cfg BatchConfig) *Batcher {
	if cfg.Size <= 0 {
		cfg.Size = defaultBatchSize
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultBatchTimeout
	}
	b := &Batcher{
		db: db, gen: gen,
		size: cfg.Size, timeout: cfg.Timeout, commit: cfg.CommitTimeout,
		ch:   make(chan *batchReq, cfg.Size*4),
		done: make(chan struct{}),
	}
	go b.run()
	return b
}

func (b *Batcher) Submit(ctx context.Context, sqlText string, args []any, returns bool) (*BatchResult, error) {
	// A request whose deadline has already passed must not be queued: the
	// commit runs on its own context, so once queued it would land even
	// though the caller has been told it failed.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := &batchReq{sqlText: sqlText, args: args, returns: returns, reply: make(chan batchReply, 1)}
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return nil, errors.New("batcher: closed")
	}
	// Recheck under the same lock that guards the queue: a deadline that
	// expires between the check above and the push must not slip through.
	if err := ctx.Err(); err != nil {
		b.mu.RUnlock()
		return nil, err
	}
	select {
	case b.ch <- r:
		b.mu.RUnlock()
	case <-ctx.Done():
		b.mu.RUnlock()
		return nil, ctx.Err()
	}
	select {
	case resp := <-r.reply:
		return &resp.res, resp.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Batcher) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	close(b.ch)
	b.mu.Unlock()
	<-b.done
	return nil
}

func (b *Batcher) run() {
	defer close(b.done)
	for first := range b.ch {
		b.commitBatch(b.next(first))
	}
}

// next collects the batch a lone request starts: the request itself, then
// whatever else is queued, up to batch_size or until the window closes.
func (b *Batcher) next(first *batchReq) []*batchReq {
	batch := []*batchReq{first}
	timer := time.NewTimer(b.timeout)
fill:
	for len(batch) < b.size {
		select {
		case r, ok := <-b.ch:
			if !ok {
				break fill
			}
			batch = append(batch, r)
		case <-timer.C:
			break fill
		}
	}
	timer.Stop()
	return batch
}
