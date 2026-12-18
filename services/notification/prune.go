package notification

import (
	"context"
	"log/slog"
	"time"
)

// pruneEvery is how often KeepPruning forgets old event IDs.
const pruneEvery = time.Hour

// KeepPruning forgets event IDs older than InboxKeep, now and then every
// pruneEvery, until ctx ends. prune is Store.Prune. A failure is logged and tried again next time:
// until then the inbox only grows.
func KeepPruning(ctx context.Context, prune func(ctx context.Context, before time.Time) (int64, error), logger *slog.Logger) {
	for {
		n, err := prune(ctx, time.Now().Add(-InboxKeep))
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
