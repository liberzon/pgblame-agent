package buffer

import (
	"context"
	"testing"
	"time"
)

func TestLastRawRoundTrip(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()

	hash := [16]byte{1, 2, 3}
	got, err := b.GetLastRaw(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("expected miss, got %+v", got)
	}

	now := time.Now().UTC().Truncate(time.Second)
	in := LastRaw{
		QueryHash:       hash,
		QueryID:         42,
		Calls:           100,
		TotalExecTimeMs: 12.5,
		Rows:            500,
		SharedBlksHit:   8,
		SharedBlksRead:  2,
		QueryPreview:    "SELECT 1",
		CapturedAt:      now,
	}
	if err := b.PutLastRaw(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err = b.GetLastRaw(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Calls != 100 || got.QueryPreview != "SELECT 1" {
		t.Fatalf("unexpected round-trip: %+v", got)
	}

	in.Calls = 250
	if err := b.PutLastRaw(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, _ = b.GetLastRaw(ctx, hash)
	if got.Calls != 250 {
		t.Fatalf("upsert failed: %+v", got)
	}
}

func TestOutboxLifecycle(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()

	now := time.Now().UTC()
	if err := b.EnqueuePayload(ctx, now, []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := b.EnqueuePayload(ctx, now.Add(time.Second), []byte(`{"a":2}`)); err != nil {
		t.Fatal(err)
	}

	items, err := b.DrainBatch(ctx, time.Now(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	// Ack the first.
	if err := b.AckOutbox(ctx, []int64{items[0].ID}); err != nil {
		t.Fatal(err)
	}
	// Mark the second for retry far in the future.
	if err := b.RetryLater(ctx, items[1].ID, "boom", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Now should be empty (ack'd one is gone, retry-later is in the future).
	items, _ = b.DrainBatch(ctx, time.Now(), 10)
	if len(items) != 0 {
		t.Fatalf("expected 0 ready items, got %d", len(items))
	}

	// Pruning past the captured_at should drop the retry-later one too.
	n, err := b.PruneStale(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected 1 pruned, got %d", n)
	}
}
