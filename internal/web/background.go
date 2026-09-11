package web

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tombreit/surl/internal/backup"
	"github.com/tombreit/surl/internal/store"
)

// hitBuffer keeps redirect counting off the request path.
//
// A redirect must never wait on a database write, so hits go into a buffered
// channel and one goroutine folds them into per-day totals every few seconds.
// A full channel drops the count: a lost hit is not worth a slow redirect.
type hitBuffer struct {
	ch    chan store.Hit
	store *store.Store

	done    chan struct{} // closed to ask run to write what it has and stop
	stopped chan struct{} // closed by run once that last write is done
	started atomic.Bool
	once    sync.Once
}

func newHitBuffer(st *store.Store) *hitBuffer {
	return &hitBuffer{
		ch:      make(chan store.Hit, 1024),
		store:   st,
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

func (h *hitBuffer) record(linkID int64, at time.Time) {
	select {
	case h.ch <- store.Hit{LinkID: linkID, Day: at.Format("2006-01-02"), At: at}:
	default:
		slog.Debug("hit buffer full, dropping count")
	}
}

// Close writes out whatever is still buffered and returns once it has been.
//
// It waits because the database is closed and the process exits as soon as it
// returns: a flush still in flight then would lose the last few seconds of
// counts. The wait is bounded, so a database that will not take the write
// cannot hold the shutdown open.
func (h *hitBuffer) Close() {
	h.once.Do(func() { close(h.done) })
	if !h.started.Load() {
		return
	}
	select {
	case <-h.stopped:
	case <-time.After(10 * time.Second):
		slog.Warn("gave up waiting for buffered visit counts to be written")
	}
}

// run folds buffered hits into the database until Close is called.
//
// It deliberately does not stop when the process is told to shut down. The
// server goes on answering the redirects already in flight for a moment after
// that, and their hits count too; Close, called once the server has stopped,
// is what ends it.
func (h *hitBuffer) run() {
	defer close(h.stopped)

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	var pending []store.Hit
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if err := h.store.RecordHits(context.Background(), pending); err != nil {
			slog.Warn("record hits", "err", err, "dropped", len(pending))
		}
		pending = pending[:0]
	}

	for {
		select {
		case hit := <-h.ch:
			pending = append(pending, hit)
			if len(pending) >= 512 {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-h.done:
			// This goroutine is the only reader, so what the channel holds now
			// is everything recorded before the server stopped.
			for len(h.ch) > 0 {
				pending = append(pending, <-h.ch)
			}
			flush()
			return
		}
	}
}

// StartBackground launches the visit-count flusher and the nightly
// maintenance job.
func (a *App) StartBackground(ctx context.Context) {
	a.hits.started.Store(true)
	go a.hits.run()

	go func() {
		// The login limiter's aged-out counters are dropped hourly rather than
		// only in the nightly maintenance, so a spray of unique usernames or
		// addresses cannot grow the map without bound for a whole day.
		limiterTick := time.NewTicker(time.Hour)
		defer limiterTick.Stop()

		// Once shortly after start, so a fresh deployment has a snapshot and a
		// CSV export on disk without waiting for the small hours.
		select {
		case <-time.After(30 * time.Second):
			a.maintenance(ctx)
		case <-ctx.Done():
			return
		}

		for {
			next := nextRun(time.Now().UTC(), 3)
			select {
			case <-time.After(time.Until(next)):
				a.maintenance(ctx)
			case <-limiterTick.C:
				a.limiter.gc(time.Now().UTC())
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (a *App) maintenance(ctx context.Context) {
	if err := backup.Run(ctx, a.cfg, a.store); err != nil {
		slog.Error("maintenance backup failed", "err", err)
	}
	a.limiter.gc(time.Now().UTC())
}

// nextRun returns the next occurrence of the given UTC hour.
func nextRun(now time.Time, hour int) time.Time {
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.UTC)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

// Close writes out any visit counts still buffered in memory. Call it once the
// server has stopped taking requests, and before the database is closed.
func (a *App) Close() { a.hits.Close() }
