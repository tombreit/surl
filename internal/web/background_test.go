package web

import (
	"context"
	"testing"
	"time"

	"github.com/tombreit/surl/internal/model"
)

// TestCloseWritesBufferedHits: Close must not return until what was buffered is
// in the database, because the database is closed and the process exits
// straight after it.
func TestCloseWritesBufferedHits(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	link := &model.Link{Slug: "counted", TargetURL: "https://example.org/",
		CreatedBy: "alice", CreatedAt: time.Now().UTC()}
	if err := st.CreateLink(ctx, link); err != nil {
		t.Fatal(err)
	}

	h := newHitBuffer(st)
	h.started.Store(true)
	go h.run()
	for range 3 {
		h.record(link.ID, time.Now().UTC())
	}
	h.Close()

	got, err := st.BySlug(ctx, "counted")
	if err != nil {
		t.Fatal(err)
	}
	if got.HitCount != 3 {
		t.Errorf("hit_count = %d right after Close, want 3", got.HitCount)
	}

	// A buffer that was never started has nothing to wait for.
	done := make(chan struct{})
	go func() { newHitBuffer(st).Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("Close waited on a buffer that was never started")
	}
}
