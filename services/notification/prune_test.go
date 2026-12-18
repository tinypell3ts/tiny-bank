package notification

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

func TestKeepPruningPrunesAtOnceAndStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var pruned []time.Time
	prune := func(_ context.Context, before time.Time) (int64, error) {
		pruned = append(pruned, before)
		cancel()
		return 3, nil
	}
	done := make(chan struct{})
	go func() {
		KeepPruning(ctx, prune, slog.New(slog.DiscardHandler))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("KeepPruning didn't stop when its context ended")
	}
	if len(pruned) != 1 {
		t.Fatalf("pruned %d times, want 1", len(pruned))
	}
	if age := time.Since(pruned[0]); age < InboxKeep || age > InboxKeep+time.Minute {
		t.Errorf("pruned before %v ago, want InboxKeep (%v)", age, InboxKeep)
	}
}
