package notification

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tinypell3ts/tiny-bank/pkg/kafka"
	"github.com/tinypell3ts/tiny-bank/pkg/kit"
	"github.com/tinypell3ts/tiny-bank/pkg/money"
	transactionv1 "github.com/tinypell3ts/tiny-bank/proto/transaction/v1"
)

// Applier is what the event handler needs. *Store implements it; it's an
// interface so handler tests can use a fake instead of Postgres.
type Applier interface {
	Apply(ctx context.Context, c Change) (applied bool, err error)
}

// TransferEvents applies the transaction service's TransferChanged events
// to the feeds. Its Handle is a kafka.Handler.
type TransferEvents struct {
	feeds  Applier
	logger *slog.Logger
	events *prometheus.CounterVec
}

// NewTransferEvents returns a handler that applies events to feeds, logging
// to logger and counting events in reg.
func NewTransferEvents(feeds Applier, logger *slog.Logger, reg prometheus.Registerer) *TransferEvents {
	events := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "notification_transfer_events_total",
		Help: "TransferChanged events handled, by result: applied, repeat (already applied) or skipped (malformed, so in no feed).",
	}, []string{"result"})
	reg.MustRegister(events)
	// Start each result at 0, so Prometheus sees the first event after a
	// scrape as an increase. Events handled before a pod's first scrape are
	// in the first value it sees, so the dashboard adds that for new pods.
	for _, result := range []string{"applied", "repeat", "skipped"} {
		events.WithLabelValues(result)
	}
	return &TransferEvents{feeds: feeds, logger: logger, events: events}
}

// Handle applies one event. Delivery is at least once, so a repeat is
// expected, and the store skips it. An event that can never be applied, one
// that isn't a TransferChanged, has a kind or state this service doesn't
// know, or holds something the database can't store, is logged, counted and skipped: retrying it would hold up every
// event after it on its partition, forever. Any other error, like the
// database being down, is returned, so Consume offers the event again.
func (e *TransferEvents) Handle(ctx context.Context, m kafka.Message) error {
	var ev transactionv1.TransferChanged
	if err := proto.Unmarshal(m.Value, &ev); err != nil {
		e.skip(ctx, m, fmt.Errorf("%w: not a TransferChanged: %w", ErrMalformed, err))
		return nil
	}
	applied, err := e.feeds.Apply(ctx, changeFromProto(&ev))
	if errors.Is(err, ErrMalformed) {
		e.skip(ctx, m, err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("apply transfer event: %w", err)
	}
	result := "applied"
	if !applied {
		result = "repeat"
	}
	e.events.WithLabelValues(result).Inc()
	return nil
}

// skip records that m is in no feed, and why: the log says which message.
func (e *TransferEvents) skip(ctx context.Context, m kafka.Message, why error) {
	e.logger.ErrorContext(ctx, "skipped an event no feed can show", "topic", m.Topic,
		"partition", m.Partition, "offset", m.Offset, "error", why)
	e.events.WithLabelValues("skipped").Inc()
}

// changeFromProto turns an event into a Change, leniently: anything it can't
// read (an ID that isn't a UUID, a currency or enum value it doesn't know)
// becomes a zero value, which Change.Validate refuses.
func changeFromProto(ev *transactionv1.TransferChanged) Change {
	t := ev.GetTransfer()
	id := func(s string) uuid.UUID {
		u, _ := kit.ParseUUID(s) // uuid.Nil() if it isn't one
		return u
	}
	currency, _ := money.ParseCurrency(t.GetCurrency()) // the zero Currency if unknown
	return Change{
		EventID:       id(ev.GetEventId()),
		OccurredAt:    timeFromProto(ev.GetOccurredAt()),
		TransferID:    id(t.GetId()),
		Kind:          transferKinds[t.GetKind()],
		From:          id(t.GetFromAccountId()),
		To:            id(t.GetToAccountId()),
		Amount:        money.New(t.GetAmount(), currency),
		State:         transferStates[t.GetState()],
		FailureReason: t.GetFailureReason(),
		CreatedAt:     timeFromProto(t.GetCreatedAt()),
	}
}

// timeFromProto is ts, or the zero time if it's missing or invalid
// (AsTime would give 1970 for a missing one).
func timeFromProto(ts *timestamppb.Timestamp) time.Time {
	if ts.CheckValid() != nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// transferKinds and transferStates map the event's enums to the feed's. A
// value missing here becomes "", which Change.Validate refuses.
var (
	transferKinds = map[transactionv1.TransferKind]TransferKind{
		transactionv1.TransferKind_TRANSFER_KIND_TRANSFER: TransferBetweenAccounts,
		transactionv1.TransferKind_TRANSFER_KIND_DEPOSIT:  TransferDeposit,
	}
	transferStates = map[transactionv1.TransferState]State{
		transactionv1.TransferState_TRANSFER_STATE_PENDING:   StatePending,
		transactionv1.TransferState_TRANSFER_STATE_COMPLETED: StateCompleted,
		transactionv1.TransferState_TRANSFER_STATE_FAILED:    StateFailed,
	}
)
