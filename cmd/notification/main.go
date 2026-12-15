// Command notification is the notification service: it keeps each account's
// feed, the money moving in and out of it that a customer sees in their app,
// built from the transaction service's events.
//
// Everything every database service does (config, logs, connecting and
// migrating before serving, probes, metrics, graceful shutdown) is db.Run.
// What's here is only what makes it the notification service: its
// migrations, its routes and its event consumer.
package main

import (
	"context"

	"github.com/monzo/typhon"

	"github.com/tinypell3ts/tiny-bank/pkg/db"
	"github.com/tinypell3ts/tiny-bank/pkg/kafka"
	"github.com/tinypell3ts/tiny-bank/pkg/kit"
	"github.com/tinypell3ts/tiny-bank/services/notification"
	"github.com/tinypell3ts/tiny-bank/services/transaction"
)

// run is the whole service. Tests run it with kittest.Start.
var run = db.Run("notification", notification.Migrations(), routes)

func main() { kit.Main("notification", run) }

// consumerGroup is the service's Kafka consumer group: its pods share the
// topic's partitions, and Kafka keeps how far the group has read.
const consumerGroup = "notification"

// routes is the feed API, on the service's database, plus two things in the
// background: the consumer, which applies the transaction service's events
// to the feeds, and the pruner, which forgets old event IDs. KAFKA_BROKERS,
// required, is where Kafka is (set in deploy/values/notification.yaml).
func routes(router *typhon.Router, deps db.Deps) error {
	brokers, err := kafka.Brokers(deps.Getenv)
	if err != nil {
		return err
	}
	store := notification.NewStore(deps.Pool)
	notification.RegisterRoutes(router, store, deps.Logger)
	events := notification.NewTransferEvents(store, deps.Logger, deps.Metrics)
	deps.Background(func(ctx context.Context) {
		err := kafka.Consume(ctx, brokers, consumerGroup, []string{transaction.TransfersTopic}, events.Handle, deps.Logger)
		if err != nil {
			deps.Logger.ErrorContext(ctx, "transfer events: no consumer, so feeds aren't updated", "error", err)
		}
	})
	deps.Background(func(ctx context.Context) { notification.KeepPruning(ctx, store, deps.Logger) })
	return nil
}
