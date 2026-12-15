//go:build integration

package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tinypell3ts/tiny-bank/pkg/db/dbtest"
	"github.com/tinypell3ts/tiny-bank/pkg/kit/kittest"
)

// TestNotificationServiceStarts runs the real service against Postgres: it
// migrates before serving, and answers a feed request.
func TestNotificationServiceStarts(t *testing.T) {
	base, logs := kittest.Start(t, run, map[string]string{"DATABASE_URL": dbtest.Database(t)})
	if !strings.Contains(logs.String(), `"applied":["00001_create_feed.sql"]`) {
		t.Errorf("expected the migration to be logged, got:\n%s", logs)
	}
	status, body := kittest.Get(t, base+"/accounts/a11ce000-0000-4000-8000-000000000001/feed")
	if status != http.StatusOK || !strings.Contains(body, `"account_id":"a11ce000-0000-4000-8000-000000000001"`) {
		t.Errorf("GET feed = %d %s, want 200 and an empty feed", status, body)
	}
}
