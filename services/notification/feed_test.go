package notification

import (
	"errors"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/tinypell3ts/tiny-bank/pkg/money"
)

var (
	alice = uuid.MustParse("a11ce000-0000-4000-8000-000000000001")
	bob   = uuid.MustParse("b0b00000-0000-4000-8000-000000000002")
)

// change is an event for a £3 transfer from alice to bob (or a deposit
// into bob, with from uuid.Nil()) in state.
func change(from uuid.UUID, state State) Change {
	kind, reason := TransferBetweenAccounts, ""
	if from == uuid.Nil() {
		kind = TransferDeposit
	}
	if state == StateFailed {
		reason = "precondition_failed.insufficient_funds"
	}
	created := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	return Change{
		EventID: uuid.New(), OccurredAt: created.Add(time.Second), TransferID: uuid.MustParse("7f000000-0000-4000-8000-000000000003"),
		Kind: kind, From: from, To: bob, Amount: money.New(300, money.GBP()),
		State: state, FailureReason: reason, CreatedAt: created,
	}
}

// TestItemsShowAPayeeOnlyMoneyThatArrived: the payer sees a transfer in
// every state; the payee only once it's completed, so never a pending
// payment that might not come, or why someone else's failed.
func TestItemsShowAPayeeOnlyMoneyThatArrived(t *testing.T) {
	tests := []struct {
		name  string
		c     Change
		feeds map[uuid.UUID]ItemKind // account -> the kind of item it gets
	}{
		{"pending transfer", change(alice, StatePending), map[uuid.UUID]ItemKind{alice: ItemTransferOut}},
		{"failed transfer", change(alice, StateFailed), map[uuid.UUID]ItemKind{alice: ItemTransferOut}},
		{"completed transfer", change(alice, StateCompleted), map[uuid.UUID]ItemKind{alice: ItemTransferOut, bob: ItemTransferIn}},
		{"pending deposit", change(uuid.Nil(), StatePending), map[uuid.UUID]ItemKind{bob: ItemDeposit}},
		{"failed deposit", change(uuid.Nil(), StateFailed), map[uuid.UUID]ItemKind{bob: ItemDeposit}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := map[uuid.UUID]ItemKind{}
			for _, it := range tt.c.Items() {
				got[it.AccountID] = it.Kind
				if it.TransferID != tt.c.TransferID || it.Amount != tt.c.Amount || it.State != tt.c.State ||
					it.FailureReason != tt.c.FailureReason || !it.CreatedAt.Equal(tt.c.CreatedAt) || !it.UpdatedAt.Equal(tt.c.OccurredAt) {
					t.Errorf("item %+v doesn't match its change %+v", it, tt.c)
				}
			}
			if !reflect.DeepEqual(got, tt.feeds) {
				t.Errorf("feeds = %v, want %v", got, tt.feeds)
			}
		})
	}
}

// TestItemsNameTheOtherAccount: each side's counterparty is the other
// account, and a deposit has none.
func TestItemsNameTheOtherAccount(t *testing.T) {
	for _, it := range change(alice, StateCompleted).Items() {
		if want := map[uuid.UUID]uuid.UUID{alice: bob, bob: alice}[it.AccountID]; it.Counterparty != want {
			t.Errorf("%s's counterparty = %v, want %v", it.Kind, it.Counterparty, want)
		}
	}
	if it := change(uuid.Nil(), StateCompleted).Items()[0]; it.Counterparty != uuid.Nil() {
		t.Errorf("deposit's counterparty = %v, want none", it.Counterparty)
	}
}

// TestValidateRefusesWhatNoFeedCanShow: each broken event is ErrMalformed,
// so the consumer can skip it rather than retry it for ever, and a kind it
// doesn't know goes in no feed.
func TestValidateRefusesWhatNoFeedCanShow(t *testing.T) {
	for _, ok := range []Change{change(alice, StatePending), change(alice, StateFailed), change(uuid.Nil(), StateCompleted)} {
		if err := ok.Validate(); err != nil {
			t.Errorf("Validate(%s %s) = %v, want nil", ok.Kind, ok.State, err)
		}
	}
	broken := map[string]func(*Change){
		"no event ID":           func(c *Change) { c.EventID = uuid.Nil() },
		"no time":               func(c *Change) { c.CreatedAt = time.Time{} },
		"unknown kind":          func(c *Change) { c.Kind = "refund" },
		"transfer with no from": func(c *Change) { c.From = uuid.Nil() },
		"transfer to itself":    func(c *Change) { c.From = c.To },
		"deposit with a from":   func(c *Change) { c.Kind = TransferDeposit },
		"zero amount":           func(c *Change) { c.Amount = money.New(0, money.GBP()) },
		"over the most":         func(c *Change) { c.Amount = money.New(money.MaxAmount+1, money.GBP()) },
		"no currency":           func(c *Change) { c.Amount = money.New(300, money.Currency{}) },
		"unknown state":         func(c *Change) { c.State = "" },
		"failed with no reason": func(c *Change) { c.State = StateFailed },
		"reason but not failed": func(c *Change) { c.FailureReason = "precondition_failed.insufficient_funds" },
	}
	for name, breakIt := range broken {
		t.Run(name, func(t *testing.T) {
			c := change(alice, StateCompleted)
			breakIt(&c)
			if err := c.Validate(); !errors.Is(err, ErrMalformed) {
				t.Errorf("Validate = %v, want ErrMalformed", err)
			}
		})
	}
	unknown := change(alice, StateCompleted)
	unknown.Kind = "refund"
	if items := unknown.Items(); len(items) != 0 {
		t.Errorf("Items of an unknown kind = %+v, want none", items)
	}
}
