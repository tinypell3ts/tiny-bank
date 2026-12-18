package notification

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tinypell3ts/tiny-bank/pkg/kafka"
	transactionv1 "github.com/tinypell3ts/tiny-bank/proto/transaction/v1"
)

// fakeApplier records what it's given and answers as told. It runs Validate,
// as the real Store does first.
type fakeApplier struct {
	got     []Change
	applied bool
	err     error
}

func (f *fakeApplier) Apply(_ context.Context, c Change) (bool, error) {
	if err := c.Validate(); err != nil {
		return false, err
	}
	f.got = append(f.got, c)
	return f.applied, f.err
}

// event is a TransferChanged for a completed £3 transfer from alice to bob.
func event() *transactionv1.TransferChanged {
	at := timestamppb.New(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC))
	return &transactionv1.TransferChanged{
		EventId: uuid.New().String(), OccurredAt: at,
		Transfer: &transactionv1.Transfer{
			Id: uuid.New().String(), Kind: transactionv1.TransferKind_TRANSFER_KIND_TRANSFER,
			FromAccountId: alice.String(), ToAccountId: bob.String(), Currency: "GBP", Amount: 300,
			State: transactionv1.TransferState_TRANSFER_STATE_COMPLETED, CreatedAt: at, UpdatedAt: at,
		},
	}
}

func message(t *testing.T, ev *transactionv1.TransferChanged) kafka.Message {
	t.Helper()
	b, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return kafka.Message{Topic: "transaction.transfers", Offset: 7, Value: b}
}

func newEvents(feeds Applier) (*TransferEvents, *strings.Builder) {
	var logs strings.Builder
	return NewTransferEvents(feeds, slog.New(slog.NewJSONHandler(&logs, nil)), prometheus.NewRegistry()), &logs
}

func TestHandleAppliesTheEventAsAChange(t *testing.T) {
	feeds := &fakeApplier{applied: true}
	events, _ := newEvents(feeds)
	ev := event()
	if err := events.Handle(t.Context(), message(t, ev)); err != nil {
		t.Fatal(err)
	}
	if len(feeds.got) != 1 {
		t.Fatalf("applied %d changes, want 1", len(feeds.got))
	}
	c := feeds.got[0]
	if c.EventID.String() != ev.GetEventId() || c.TransferID.String() != ev.GetTransfer().GetId() ||
		c.Kind != TransferBetweenAccounts || c.From != alice || c.To != bob || c.State != StateCompleted ||
		c.Amount.Amount() != 300 || c.Amount.Currency().Code() != "GBP" ||
		!c.OccurredAt.Equal(ev.GetOccurredAt().AsTime()) || !c.CreatedAt.Equal(ev.GetTransfer().GetCreatedAt().AsTime()) {
		t.Errorf("change = %+v, want the event's transfer", c)
	}
	if got := testutil.ToFloat64(events.events.WithLabelValues("applied")); got != 1 {
		t.Errorf("applied count = %v, want 1", got)
	}
}

// TestEveryResultStartsAtZero: Prometheus can't see an increase in a series
// that didn't exist before it, so it would miss the first skipped event.
func TestEveryResultStartsAtZero(t *testing.T) {
	events, _ := newEvents(&fakeApplier{})
	if n := testutil.CollectAndCount(events.events); n != 3 {
		t.Errorf("%d series before any event, want applied, repeat and skipped", n)
	}
}

func TestHandleCountsARepeat(t *testing.T) {
	events, _ := newEvents(&fakeApplier{applied: false})
	if err := events.Handle(t.Context(), message(t, event())); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(events.events.WithLabelValues("repeat")); got != 1 {
		t.Errorf("repeat count = %v, want 1", got)
	}
}

// TestHandleSkipsWhatNoFeedCanShow: retrying these would hold up their
// partition forever, so each is logged, counted and skipped.
func TestHandleSkipsWhatNoFeedCanShow(t *testing.T) {
	broken := map[string]func(*transactionv1.TransferChanged){
		"unknown kind":     func(e *transactionv1.TransferChanged) { e.Transfer.Kind = 99 },
		"unknown state":    func(e *transactionv1.TransferChanged) { e.Transfer.State = 99 },
		"unknown currency": func(e *transactionv1.TransferChanged) { e.Transfer.Currency = "XXX" },
		"bad account ID":   func(e *transactionv1.TransferChanged) { e.Transfer.ToAccountId = "bob" },
		"no event time":    func(e *transactionv1.TransferChanged) { e.OccurredAt = nil },
		"no transfer":      func(e *transactionv1.TransferChanged) { e.Transfer = nil },
	}
	for name, breakIt := range broken {
		t.Run(name, func(t *testing.T) {
			feeds := &fakeApplier{applied: true}
			events, logs := newEvents(feeds)
			ev := event()
			breakIt(ev)
			if err := events.Handle(t.Context(), message(t, ev)); err != nil {
				t.Fatalf("err = %v, want nil: a malformed event is skipped, not retried", err)
			}
			if len(feeds.got) != 0 || testutil.ToFloat64(events.events.WithLabelValues("skipped")) != 1 {
				t.Errorf("applied %d, skipped count %v; want none applied and one skipped",
					len(feeds.got), testutil.ToFloat64(events.events.WithLabelValues("skipped")))
			}
			if !strings.Contains(logs.String(), "skipped an event") || !strings.Contains(logs.String(), `"offset":7`) {
				t.Errorf("logs = %s, want the skip logged with its offset", logs)
			}
		})
	}
}

func TestHandleSkipsAMessageThatIsntAnEvent(t *testing.T) {
	events, _ := newEvents(&fakeApplier{})
	if err := events.Handle(t.Context(), kafka.Message{Value: []byte{0xff, 0xff}}); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if got := testutil.ToFloat64(events.events.WithLabelValues("skipped")); got != 1 {
		t.Errorf("skipped count = %v, want 1", got)
	}
}

func TestHandleRetriesAFailureThatCanPass(t *testing.T) {
	events, _ := newEvents(&fakeApplier{err: errors.New("database is down")})
	if err := events.Handle(t.Context(), message(t, event())); err == nil {
		t.Fatal("err = nil, want the failure returned so the event is offered again")
	}
}
