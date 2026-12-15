package notification

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/monzo/typhon"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tinypell3ts/tiny-bank/pkg/kit"
	"github.com/tinypell3ts/tiny-bank/pkg/money"
	"github.com/tinypell3ts/tiny-bank/pkg/obs"
	notificationv1 "github.com/tinypell3ts/tiny-bank/proto/notification/v1"
)

// fakeFeeds keeps feeds in memory. The Store's own rules are tested against
// Postgres in store_integration_test.go.
type fakeFeeds struct {
	feeds map[uuid.UUID][]Item
	err   error
}

func (f fakeFeeds) Feed(_ context.Context, account uuid.UUID) ([]Item, error) {
	return f.feeds[account], f.err
}

// serve sends one GET to the notification API as it runs in production,
// behind kit.Handler's filters.
func serve(t *testing.T, feeds Feeds, path string) *httptest.ResponseRecorder {
	t.Helper()
	router := typhon.Router{}
	RegisterRoutes(&router, feeds, slog.New(slog.DiscardHandler))
	h := kit.Handler(slog.New(slog.DiscardHandler), obs.NewRegistry(), &router, new(atomic.Bool), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("error body isn't JSON: %v: %s", err, rec.Body)
	}
	return e.Code
}

func TestFeedShowsEachItemAsTheContractSays(t *testing.T) {
	created := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	in := Item{
		AccountID: bob, TransferID: uuid.New(), Kind: ItemTransferIn, Counterparty: alice,
		Amount: money.New(300, money.GBP()), State: StateCompleted, CreatedAt: created, UpdatedAt: created.Add(time.Second),
	}
	deposit := Item{
		AccountID: bob, TransferID: uuid.New(), Kind: ItemDeposit,
		Amount: money.New(1000, money.GBP()), State: StatePending, CreatedAt: created.Add(-time.Hour), UpdatedAt: created.Add(-time.Hour),
	}
	rec := serve(t, fakeFeeds{feeds: map[uuid.UUID][]Item{bob: {in, deposit}}}, "/accounts/"+bob.String()+"/feed")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s; want 200", rec.Code, rec.Body)
	}
	var feed notificationv1.Feed
	if err := protojson.Unmarshal(rec.Body.Bytes(), &feed); err != nil {
		t.Fatalf("body isn't a Feed: %v: %s", err, rec.Body)
	}
	if feed.GetAccountId() != bob.String() || len(feed.GetItems()) != 2 {
		t.Fatalf("feed = %v, want bob's two items", &feed)
	}
	got := feed.GetItems()[0]
	if got.GetTransferId() != in.TransferID.String() || got.GetKind() != notificationv1.FeedItemKind_FEED_ITEM_KIND_TRANSFER_IN ||
		got.GetCounterpartyAccountId() != alice.String() || got.GetCurrency() != "GBP" || got.GetAmount() != 300 ||
		got.GetState() != notificationv1.FeedItemState_FEED_ITEM_STATE_COMPLETED ||
		!got.GetCreatedAt().AsTime().Equal(in.CreatedAt) || !got.GetUpdatedAt().AsTime().Equal(in.UpdatedAt) {
		t.Errorf("first item = %v, want £3 in from alice, completed", got)
	}
	if dep := feed.GetItems()[1]; dep.GetKind() != notificationv1.FeedItemKind_FEED_ITEM_KIND_DEPOSIT ||
		dep.GetCounterpartyAccountId() != "" || dep.GetState() != notificationv1.FeedItemState_FEED_ITEM_STATE_PENDING {
		t.Errorf("second item = %v, want a pending deposit with no counterparty", dep)
	}
}

func TestFeedOfAnAccountWithNothingIsEmpty(t *testing.T) {
	rec := serve(t, fakeFeeds{}, "/accounts/"+alice.String()+"/feed")
	var feed notificationv1.Feed
	if rec.Code != http.StatusOK || protojson.Unmarshal(rec.Body.Bytes(), &feed) != nil || len(feed.GetItems()) != 0 {
		t.Errorf("status = %d, body %s; want 200 and an empty feed", rec.Code, rec.Body)
	}
}

func TestFeedOfAnIDThatIsntCanonicalIsNotFound(t *testing.T) {
	for _, id := range []string{"nope", "A11CE000-0000-4000-8000-000000000001"} {
		rec := serve(t, fakeFeeds{}, "/accounts/"+id+"/feed")
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != "not_found.account" {
			t.Errorf("GET feed of %q = %d %s, want 404 not_found.account", id, rec.Code, rec.Body)
		}
	}
}

func TestFeedHidesAStoreFailure(t *testing.T) {
	rec := serve(t, fakeFeeds{err: errors.New("connection to 10.0.0.7 refused")}, "/accounts/"+alice.String()+"/feed")
	if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "internal_service" {
		t.Errorf("status = %d, body %s; want a 500", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.7") || strings.Contains(rec.Body.String(), "refused") {
		t.Errorf("body = %s, want the store's error hidden", rec.Body)
	}
}

// TestEveryKindAndStateHasAContractValue: an item the mapping misses would
// be UNSPECIFIED, which apps hide, so every value the store holds must map.
func TestEveryKindAndStateHasAContractValue(t *testing.T) {
	for _, k := range []ItemKind{ItemTransferIn, ItemTransferOut, ItemDeposit} {
		if itemKinds[k] == notificationv1.FeedItemKind_FEED_ITEM_KIND_UNSPECIFIED {
			t.Errorf("kind %q has no contract value", k)
		}
	}
	for _, s := range []State{StatePending, StateCompleted, StateFailed} {
		if itemStates[s] == notificationv1.FeedItemState_FEED_ITEM_STATE_UNSPECIFIED {
			t.Errorf("state %q has no contract value", s)
		}
	}
}

// TestAnItemTheContractCantShowIsLogged: a kind or state with no contract
// value is served as UNSPECIFIED, and a warning says which transfer.
func TestAnItemTheContractCantShowIsLogged(t *testing.T) {
	var logs strings.Builder
	router := typhon.Router{}
	odd := Item{AccountID: alice, TransferID: uuid.New(), Kind: "refund", Amount: money.New(300, money.GBP()), State: "reversed"}
	RegisterRoutes(&router, fakeFeeds{feeds: map[uuid.UUID][]Item{alice: {odd}}}, slog.New(slog.NewJSONHandler(&logs, nil)))
	h := kit.Handler(slog.New(slog.DiscardHandler), obs.NewRegistry(), &router, new(atomic.Bool), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/accounts/"+alice.String()+"/feed", nil))
	var feed notificationv1.Feed
	if err := protojson.Unmarshal(rec.Body.Bytes(), &feed); err != nil || len(feed.GetItems()) != 1 ||
		feed.GetItems()[0].GetKind() != notificationv1.FeedItemKind_FEED_ITEM_KIND_UNSPECIFIED {
		t.Fatalf("feed = %s, want the item with an unspecified kind", rec.Body)
	}
	for _, want := range []string{`"kind":"refund"`, `"state":"reversed"`, odd.TransferID.String()} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs = %s, want a warning naming %s", logs.String(), want)
		}
	}
}
