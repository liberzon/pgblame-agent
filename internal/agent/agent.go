// Package agent orchestrates collect → diff → enqueue → drain on a timer.
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/liberzon/pgblame-agent/internal/buffer"
	"github.com/liberzon/pgblame-agent/internal/collector"
	"github.com/liberzon/pgblame-agent/internal/sender"
)

const (
	maxStaleAge      = time.Hour
	drainBatchSize   = 50
	maxSnapshotsPerPayload = 500
)

// Agent owns the run loop.
type Agent struct {
	Collector    *collector.Collector
	Buffer       *buffer.Buffer
	Sender       *sender.Sender // optional; if nil, no upload
	Interval     time.Duration
	AgentVersion string
}

// snapshotJSON matches api/contract.md.
type snapshotJSON struct {
	QueryHash       string  `json:"query_hash"`
	QueryPreview    string  `json:"query_preview"`
	CallsDelta      int64   `json:"calls_delta"`
	RowsDelta       int64   `json:"rows_delta"`
	TotalExecTimeMs float64 `json:"total_exec_time_ms"`
	MeanExecTimeMs  float64 `json:"mean_exec_time_ms"`
	SharedBlksHit   int64   `json:"shared_blks_hit,omitempty"`
	SharedBlksRead  int64   `json:"shared_blks_read,omitempty"`
}

type payloadJSON struct {
	CapturedAt      string         `json:"captured_at"`
	IntervalSeconds int            `json:"interval_seconds"`
	AgentVersion    string         `json:"agent_version"`
	Snapshots       []snapshotJSON `json:"snapshots"`
}

// Run blocks, ticking every Interval until ctx is canceled.
func (a *Agent) Run(ctx context.Context) error {
	tick := time.NewTicker(a.Interval)
	defer tick.Stop()

	a.cycle(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			a.cycle(ctx)
		}
	}
}

func (a *Agent) cycle(ctx context.Context) {
	if err := a.collectAndEnqueue(ctx); err != nil {
		log.Printf("collect: %v", err)
	}
	if a.Sender != nil {
		if err := a.drainOutbox(ctx); err != nil {
			log.Printf("drain: %v", err)
		}
	}
	if _, err := a.Buffer.PruneStale(ctx, time.Now().Add(-maxStaleAge)); err != nil {
		log.Printf("prune: %v", err)
	}
}

func (a *Agent) collectAndEnqueue(ctx context.Context) error {
	rows, err := a.Collector.Collect(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	snapshots := make([]snapshotJSON, 0, len(rows))

	for _, r := range rows {
		prev, err := a.Buffer.GetLastRaw(ctx, r.QueryHash)
		if err != nil {
			return fmt.Errorf("last_raw read: %w", err)
		}

		// Always update last_raw with the new absolute counters.
		newLast := buffer.LastRaw{
			QueryHash:       r.QueryHash,
			QueryID:         r.QueryID,
			Calls:           r.Calls,
			TotalExecTimeMs: r.TotalExecTimeMs,
			Rows:            r.Rows,
			SharedBlksHit:   r.SharedBlksHit,
			SharedBlksRead:  r.SharedBlksRead,
			QueryPreview:    r.QueryPreview,
			CapturedAt:      now,
		}
		if err := a.Buffer.PutLastRaw(ctx, newLast); err != nil {
			return fmt.Errorf("last_raw write: %w", err)
		}

		// First sighting — no delta to ship; we'll diff next tick.
		if prev == nil {
			continue
		}

		// Detect a pg_stat_statements_reset() (counters went down). Skip the
		// delta this tick; next tick will diff against the post-reset baseline.
		if r.Calls < prev.Calls {
			continue
		}

		callsDelta := r.Calls - prev.Calls
		if callsDelta == 0 {
			continue // query didn't run this interval — nothing to report
		}

		totalDelta := r.TotalExecTimeMs - prev.TotalExecTimeMs
		if totalDelta < 0 {
			totalDelta = 0
		}
		rowsDelta := r.Rows - prev.Rows
		if rowsDelta < 0 {
			rowsDelta = 0
		}
		hitDelta := r.SharedBlksHit - prev.SharedBlksHit
		if hitDelta < 0 {
			hitDelta = 0
		}
		readDelta := r.SharedBlksRead - prev.SharedBlksRead
		if readDelta < 0 {
			readDelta = 0
		}

		mean := 0.0
		if callsDelta > 0 {
			mean = totalDelta / float64(callsDelta)
		}

		snapshots = append(snapshots, snapshotJSON{
			QueryHash:       base64.StdEncoding.EncodeToString(r.QueryHash[:]),
			QueryPreview:    r.QueryPreview,
			CallsDelta:      callsDelta,
			RowsDelta:       rowsDelta,
			TotalExecTimeMs: totalDelta,
			MeanExecTimeMs:  mean,
			SharedBlksHit:   hitDelta,
			SharedBlksRead:  readDelta,
		})
	}

	if len(snapshots) == 0 {
		log.Printf("tick: %d queries seen, 0 deltas", len(rows))
		return nil
	}

	// Cap at the contract's per-payload limit; chunk if we ever exceed it.
	for i := 0; i < len(snapshots); i += maxSnapshotsPerPayload {
		end := i + maxSnapshotsPerPayload
		if end > len(snapshots) {
			end = len(snapshots)
		}
		body, err := json.Marshal(payloadJSON{
			CapturedAt:      now.Format(time.RFC3339),
			IntervalSeconds: int(a.Interval / time.Second),
			AgentVersion:    a.AgentVersion,
			Snapshots:       snapshots[i:end],
		})
		if err != nil {
			return fmt.Errorf("marshal payload: %w", err)
		}
		if err := a.Buffer.EnqueuePayload(ctx, now, body); err != nil {
			return fmt.Errorf("enqueue: %w", err)
		}
	}
	log.Printf("tick: %d queries seen, %d deltas enqueued", len(rows), len(snapshots))
	return nil
}

func (a *Agent) drainOutbox(ctx context.Context) error {
	items, err := a.Buffer.DrainBatch(ctx, time.Now(), drainBatchSize)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	var acked []int64
	for _, it := range items {
		res := a.Sender.Send(ctx, it.Payload, it.Attempts)
		switch res.Outcome {
		case sender.OutcomeAck:
			acked = append(acked, it.ID)
		case sender.OutcomeRetry:
			msg := ""
			if res.Err != nil {
				msg = res.Err.Error()
			}
			if err := a.Buffer.RetryLater(ctx, it.ID, msg, res.NextRetry); err != nil {
				log.Printf("mark retry: %v", err)
			}
		case sender.OutcomeDrop:
			log.Printf("permanent fail (status=%d): %v — dropping outbox row %d",
				res.StatusCode, res.Err, it.ID)
			acked = append(acked, it.ID)
		}
	}
	if len(acked) > 0 {
		if err := a.Buffer.AckOutbox(ctx, acked); err != nil {
			return err
		}
		log.Printf("drain: %d acked", len(acked))
	}
	return nil
}
