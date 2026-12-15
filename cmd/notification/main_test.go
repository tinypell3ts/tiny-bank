package main

import (
	"testing"

	"github.com/monzo/typhon"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/tinypell3ts/tiny-bank/pkg/db"
	"github.com/tinypell3ts/tiny-bank/pkg/kit/kittest"
)

// TestConformance checks the notification service follows every rule
// services get from pkg/kit: health, request IDs, errors and metrics.
func TestConformance(t *testing.T) {
	kittest.ConformanceOf(t, func(r *typhon.Router) {
		deps := db.Deps{Getenv: func(string) string { return "" }, Metrics: prometheus.NewRegistry()}
		if err := routes(r, deps); err != nil {
			t.Fatal(err)
		}
	})
}
