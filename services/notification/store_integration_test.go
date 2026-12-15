//go:build integration

package notification

import (
	"testing"
	"time"
	"uuid"

	"github.com/tinypell3ts/tiny-bank/pkg/db/dbtest"
	"github.com/tinypell3ts/tiny-bank/pkg/money"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(dbtest.Migrated(t, Migrations()))
}

func mustApply(t *testing.T, s *Store, c Change) bool {
	t.Helper()
	applied, err := s.Apply(t.Context(), c)
	if err != nil {
		t.Fatalf("Apply(%s %s) = %v", c.Kind, c.State, err)
	}
	return applied
}

func mustFeed(t *testing.T, s *Store, account uuid.UUID) []Item {
	t.Helper()
	items, err := s.Feed(t.Context(), account)
	if err != nil {
		t.Fatalf("Feed = %v", err)
	}
	return items
}

// next is the event after c: the same transfer, a second later, in state.
func next(c Change, state State) Change {
	c.EventID, c.OccurredAt, c.State, c.FailureReason = uuid.New(), c.OccurredAt.Add(time.Second), state, ""
	if state == StateFailed {
		c.FailureReason = "precondition_failed.insufficient_funds"
	}
	return c
}

func TestATransferReachesThePayeeOnlyOnceCompleted(t *testing.T) {
	s := newTestStore(t)
	pending := change(alice, StatePending)
	mustApply(t, s, pending)
	if got := mustFeed(t, s, bob); len(got) != 0 {
		t.Errorf("bob's feed while pending = %+v, want empty", got)
	}
	completed := next(pending, StateCompleted)
	mustApply(t, s, completed)

	out, in := mustFeed(t, s, alice), mustFeed(t, s, bob)
	if len(out) != 1 || out[0].Kind != ItemTransferOut || out[0].State != StateCompleted || out[0].Counterparty != bob ||
		out[0].Amount != money.New(300, money.GBP()) || !out[0].CreatedAt.Equal(pending.CreatedAt) || !out[0].UpdatedAt.Equal(completed.OccurredAt) {
		t.Errorf("alice's feed = %+v, want her £3 out to bob, completed at the second event", out)
	}
	if len(in) != 1 || in[0].Kind != ItemTransferIn || in[0].State != StateCompleted || in[0].Counterparty != alice {
		t.Errorf("bob's feed = %+v, want £3 in from alice, completed", in)
	}
}

func TestAFailedTransferStaysWithThePayer(t *testing.T) {
	s := newTestStore(t)
	pending := change(alice, StatePending)
	mustApply(t, s, pending)
	mustApply(t, s, next(pending, StateFailed))
	if got := mustFeed(t, s, alice); len(got) != 1 || got[0].State != StateFailed || got[0].FailureReason != "precondition_failed.insufficient_funds" {
		t.Errorf("alice's feed = %+v, want her transfer failed with its reason", got)
	}
	if got := mustFeed(t, s, bob); len(got) != 0 {
		t.Errorf("bob's feed = %+v, want empty: he never learns why alice's payment failed", got)
	}
}

func TestARepeatedEventChangesNothing(t *testing.T) {
	s := newTestStore(t)
	pending := change(alice, StatePending)
	if !mustApply(t, s, pending) {
		t.Fatal("the first delivery wasn't applied")
	}
	mustApply(t, s, next(pending, StateCompleted))
	if mustApply(t, s, pending) {
		t.Error("the pending event delivered again was applied, want it skipped")
	}
	if got := mustFeed(t, s, alice); len(got) != 1 || got[0].State != StateCompleted {
		t.Errorf("alice's feed = %+v, want her transfer still completed", got)
	}
}

// TestAFinishedItemNeverGoesBack: even an older event with an ID the inbox
// hasn't seen, arriving after a newer one, can't undo a finished item.
func TestAFinishedItemNeverGoesBack(t *testing.T) {
	s := newTestStore(t)
	pending := change(alice, StatePending)
	mustApply(t, s, next(pending, StateCompleted))
	mustApply(t, s, pending)
	mustApply(t, s, next(pending, StateFailed))
	if got := mustFeed(t, s, alice); len(got) != 1 || got[0].State != StateCompleted || got[0].FailureReason != "" {
		t.Errorf("alice's feed = %+v, want her transfer still completed", got)
	}
}

// TestAFailedApplySavesNothing: the event's ID is only kept if its feed
// changes are, so a retry after a failure applies it rather than skipping it.
func TestAFailedApplySavesNothing(t *testing.T) {
	s := newTestStore(t)
	bad := change(alice, StateCompleted)
	bad.Amount = money.New(0, money.GBP()) // the table refuses it
	if _, err := s.Apply(t.Context(), bad); err == nil {
		t.Fatal("Apply of a zero amount = nil, want the table's check to refuse it")
	}
	bad.Amount = money.New(300, money.GBP())
	if !mustApply(t, s, bad) {
		t.Error("the event, retried after a failure, wasn't applied: its ID was kept without its changes")
	}
}

func TestAFeedIsTheNewestFirstAndAtMostFeedLength(t *testing.T) {
	s := newTestStore(t)
	base := change(uuid.Nil(), StateCompleted) // deposits into bob
	var want []uuid.UUID                       // transfer IDs, newest first
	for i := range FeedLength + 2 {
		c := base
		c.EventID, c.TransferID = uuid.New(), uuid.New()
		c.CreatedAt = base.CreatedAt.Add(time.Duration(i/2) * time.Minute) // two at each moment
		mustApply(t, s, c)
		want = append(want, c.TransferID)
	}
	// Oldest first with the lower ID first in each pair, then reversed: newest
	// first, and of each pair created together, the higher ID first.
	for i := 0; i+1 < len(want); i += 2 {
		if want[i].String() > want[i+1].String() {
			want[i], want[i+1] = want[i+1], want[i]
		}
	}
	for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
		want[i], want[j] = want[j], want[i]
	}
	got := mustFeed(t, s, bob)
	if len(got) != FeedLength {
		t.Fatalf("feed has %d items, want %d", len(got), FeedLength)
	}
	for i, it := range got {
		if it.TransferID != want[i] {
			t.Fatalf("item %d = %v, want %v (newest first, ties by higher transfer ID)", i, it.TransferID, want[i])
		}
	}
}
