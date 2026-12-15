package notification

import (
	"context"
	"log/slog"
	"net/http"
	"uuid"

	"github.com/monzo/terrors"
	"github.com/monzo/typhon"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tinypell3ts/tiny-bank/pkg/kit"
	notificationv1 "github.com/tinypell3ts/tiny-bank/proto/notification/v1"
)

// Feeds is what the HTTP API needs. *Store implements it; it's an interface
// so handler tests can use a fake instead of Postgres.
type Feeds interface {
	Feed(ctx context.Context, account uuid.UUID) ([]Item, error)
}

// RegisterRoutes adds the notification API to router. Its contract is
// proto/notification/v1/notification.proto:
//
//	GET /accounts/:id/feed  Feed: an account's most recent transfers and deposits
//
// Handlers return terrors. kit.Handler turns them into responses, and logs
// and hides anything internal. logger gets a warning for any item whose kind
// or state the contract has no value for.
//
// There is no authentication yet: any caller can read any account's feed.
// The service must stay internal (ClusterIP, no Ingress).
func RegisterRoutes(router *typhon.Router, feeds Feeds, logger *slog.Logger) {
	h := handler{feeds: feeds, logger: logger}
	router.GET("/accounts/:id/feed", h.feed)
}

type handler struct {
	feeds  Feeds
	logger *slog.Logger
}

func (h handler) feed(req typhon.Request) typhon.Response {
	id, ok := kit.ParseUUID(typhon.RouterForRequest(req).Params(req)["id"])
	if !ok { // one account has one URL: anything but a canonical UUID names no account
		return typhon.Response{Error: terrors.NotFound("account", "no such account", nil)}
	}
	items, err := h.feeds.Feed(req.Context, id)
	if err != nil {
		return typhon.Response{Error: err}
	}
	feed := &notificationv1.Feed{AccountId: id.String(), Items: make([]*notificationv1.FeedItem, len(items))}
	for i, it := range items {
		feed.Items[i] = itemToProto(it)
		if _, ok := itemKinds[it.Kind]; !ok {
			h.logger.WarnContext(req.Context, "feed item has a kind the contract can't show, so apps hide it", "transfer_id", it.TransferID, "kind", it.Kind)
		}
		if _, ok := itemStates[it.State]; !ok {
			h.logger.WarnContext(req.Context, "feed item has a state the contract can't show, so apps hide it", "transfer_id", it.TransferID, "state", it.State)
		}
	}
	return kit.Respond(req, feed, http.StatusOK)
}

// itemToProto is how a feed item looks in responses (proto/notification/v1).
func itemToProto(it Item) *notificationv1.FeedItem {
	p := &notificationv1.FeedItem{
		TransferId:    it.TransferID.String(),
		Kind:          itemKinds[it.Kind],
		Currency:      it.Amount.Currency().Code(),
		Amount:        it.Amount.Amount(),
		State:         itemStates[it.State],
		FailureReason: it.FailureReason,
		CreatedAt:     timestamppb.New(it.CreatedAt),
		UpdatedAt:     timestamppb.New(it.UpdatedAt),
	}
	if it.Counterparty != uuid.Nil() {
		p.CounterpartyAccountId = it.Counterparty.String()
	}
	return p
}

// itemKinds and itemStates map the store's values to the contract's. A value
// missing here becomes UNSPECIFIED, which the contract tells callers not to
// show, so the handler logs a warning and a test checks every value is here.
var (
	itemKinds = map[ItemKind]notificationv1.FeedItemKind{
		ItemTransferIn:  notificationv1.FeedItemKind_FEED_ITEM_KIND_TRANSFER_IN,
		ItemTransferOut: notificationv1.FeedItemKind_FEED_ITEM_KIND_TRANSFER_OUT,
		ItemDeposit:     notificationv1.FeedItemKind_FEED_ITEM_KIND_DEPOSIT,
	}
	itemStates = map[State]notificationv1.FeedItemState{
		StatePending:   notificationv1.FeedItemState_FEED_ITEM_STATE_PENDING,
		StateCompleted: notificationv1.FeedItemState_FEED_ITEM_STATE_COMPLETED,
		StateFailed:    notificationv1.FeedItemState_FEED_ITEM_STATE_FAILED,
	}
)
