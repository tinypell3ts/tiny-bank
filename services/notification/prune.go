package notification

import (
	"context"
	"log/slog"
	"time"
)

// pruneEvery is how often KeepPruning forgets old event IDs.
const pruneEvery = time.Hour

// Pruner is what KeepPruning needs. *Store implements it.
type Pruner interface {
	Prune(ctx context.Context, before time.Time) (int64, error)
}

// KeepPruning forgets event IDs older than InboxKeep, now and then every
// pruneEvery, until ctx ends. A failure is logged and tried again next time:
// until then the inbox only grows.
func KeepPruning(ctx context.Context, inbox Pruner, logger *slog.Logger) {
	for {
		n, err := inbox.Prune(ctx, time.Now().Add(-InboxKeep))
		switch {
		case err != nil && ctx.Err() == nil:
			logger.ErrorContext(ctx, "prune inbox, will try again", "error", err, "retry_in", pruneEvery.String())
		case err == nil:
			logger.InfoContext(ctx, "pruned inbox", "forgotten_events", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pruneEvery):
		}
	}
}
