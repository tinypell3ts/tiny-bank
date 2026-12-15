package notification

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

type fakePruner struct {
	before []time.Time
	cancel context.CancelFunc
}

func (f *fakePruner) Prune(_ context.Context, before time.Time) (int64, error) {
	f.before = append(f.before, before)
	f.cancel()
	return 3, nil
}

func TestKeepPruningPrunesAtOnceAndStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	pruner := &fakePruner{cancel: cancel}
	done := make(chan struct{})
	go func() {
		KeepPruning(ctx, pruner, slog.New(slog.DiscardHandler))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("KeepPruning didn't stop when its context ended")
	}
	if len(pruner.before) != 1 {
		t.Fatalf("pruned %d times, want 1", len(pruner.before))
	}
	if age := time.Since(pruner.before[0]); age < InboxKeep || age > InboxKeep+time.Minute {
		t.Errorf("pruned before %v ago, want InboxKeep (%v)", age, InboxKeep)
	}
}
