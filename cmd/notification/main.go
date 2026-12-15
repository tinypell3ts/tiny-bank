// Command notification is the notification service: it keeps each account's
// feed, the money moving in and out of it that a customer sees in their app,
// built from the transaction service's events.
//
// Everything every database service does (config, logs, connecting and
// migrating before serving, probes, metrics, graceful shutdown) is db.Run.
// What's here is only what makes it the notification service: its
// migrations and its routes.
package main

import (
	"github.com/monzo/typhon"

	"github.com/tinypell3ts/tiny-bank/pkg/db"
	"github.com/tinypell3ts/tiny-bank/pkg/kit"
	"github.com/tinypell3ts/tiny-bank/services/notification"
)

// run is the whole service. Tests run it with kittest.Start.
var run = db.Run("notification", notification.Migrations(), routes)

func main() { kit.Main("notification", run) }

// routes is the feed API, on the service's database.
func routes(router *typhon.Router, deps db.Deps) error {
	notification.RegisterRoutes(router, notification.NewStore(deps.Pool), deps.Logger)
	return nil
}
