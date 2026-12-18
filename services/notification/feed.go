// Package notification is the notification service: it reads the
// transaction service's events and keeps each account's feed, the list of
// money moving in and out of it that a customer sees in their app.
//
// The feed is a view built from events, not the record of anyone's money:
// the ledger is.
package notification

import (
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/tinypell3ts/tiny-bank/pkg/money"
)

// TransferKind says where a transfer's money comes from, as the transaction
// service sends it.
type TransferKind string

const (
	// TransferBetweenAccounts moves money from one account to another.
	TransferBetweenAccounts TransferKind = "transfer"
	// TransferDeposit moves money into an account from outside the bank, so
	// it has no From.
	TransferDeposit TransferKind = "deposit"
)

// State is where a transfer is in its life: pending, then completed or
// failed, which are final.
type State string

const (
	StatePending   State = "pending"
	StateCompleted State = "completed"
	StateFailed    State = "failed"
)

// Change is one event: a transfer as it was just after it was created or
// changed state.
type Change struct {
	EventID       uuid.UUID
	OccurredAt    time.Time // when the change was saved
	TransferID    uuid.UUID
	Kind          TransferKind
	From          uuid.UUID // uuid.Nil() for a deposit
	To            uuid.UUID
	Amount        money.Money
	State         State
	FailureReason string // the ledger's terror code, once failed
	CreatedAt     time.Time
}

// ErrMalformed marks an event that can never be applied, however often it's
// tried, such as one with a kind or state this service doesn't know. It
// wraps Change.Validate's errors, and Postgres's when it refuses an event's
// values, so a caller can tell them from a failure that's worth retrying,
// like the database being down.
var ErrMalformed = errors.New("malformed event")

// Validate checks that c is something the feeds can show: a kind and state
// this service knows, the accounts its kind needs, a positive amount within
// money.MaxAmount, a reason if and only if it failed, and its IDs and times.
// Every error wraps ErrMalformed.
func (c Change) Validate() error {
	problem := func(format string, args ...any) error {
		return fmt.Errorf("%w: event %s: %s", ErrMalformed, c.EventID, fmt.Sprintf(format, args...))
	}
	switch {
	case c.EventID == uuid.Nil() || c.TransferID == uuid.Nil():
		return problem("no event or transfer ID")
	case c.OccurredAt.IsZero() || c.CreatedAt.IsZero():
		return problem("no time")
	case c.To == uuid.Nil():
		return problem("no account the money goes to")
	case c.Amount.Amount() < 1 || c.Amount.Amount() > money.MaxAmount:
		return problem("amount %d is not from 1 to %d", c.Amount.Amount(), int64(money.MaxAmount))
	case c.Amount.Currency().Code() == "":
		return problem("no currency")
	}
	switch c.Kind {
	case TransferDeposit:
		if c.From != uuid.Nil() {
			return problem("a deposit has an account it came from")
		}
	case TransferBetweenAccounts:
		if c.From == uuid.Nil() || c.From == c.To {
			return problem("a transfer needs two different accounts")
		}
	default:
		return problem("unknown kind %q", c.Kind)
	}
	switch c.State {
	case StatePending, StateCompleted, StateFailed:
	default:
		return problem("unknown state %q", c.State)
	}
	if (c.State == StateFailed) != (c.FailureReason != "") {
		return problem("a failure reason belongs to a failed transfer, and only there")
	}
	return nil
}

// ItemKind says which way money went, for the account whose feed it is.
type ItemKind string

const (
	ItemTransferIn  ItemKind = "transfer_in"
	ItemTransferOut ItemKind = "transfer_out"
	ItemDeposit     ItemKind = "deposit"
)

// Item is one transfer in one account's feed, as that account sees it.
type Item struct {
	AccountID     uuid.UUID
	TransferID    uuid.UUID
	Kind          ItemKind
	Counterparty  uuid.UUID   // the other account; uuid.Nil() for a deposit
	Amount        money.Money // always positive: Kind says which way
	State         State
	FailureReason string
	CreatedAt     time.Time
	UpdatedAt     time.Time // when it last changed: its latest event's OccurredAt
}

// Items is what change means for each account's feed. The account money
// comes from sees every state, with why it failed. The account it goes to
// sees it only once it's completed, as money that arrived: a payee is never
// told a payment is on its way that might not come, or why someone else's
// payment failed, which could say they couldn't afford it. A deposit is the
// account's own, so it's seen in every state. A kind it doesn't know goes
// in no feed (Validate refuses it).
func (c Change) Items() []Item {
	item := func(account uuid.UUID, kind ItemKind, counterparty uuid.UUID) Item {
		return Item{
			AccountID: account, TransferID: c.TransferID, Kind: kind, Counterparty: counterparty,
			Amount: c.Amount, State: c.State, FailureReason: c.FailureReason,
			CreatedAt: c.CreatedAt, UpdatedAt: c.OccurredAt,
		}
	}
	switch c.Kind {
	case TransferDeposit:
		return []Item{item(c.To, ItemDeposit, uuid.Nil())}
	case TransferBetweenAccounts:
		items := []Item{item(c.From, ItemTransferOut, c.To)}
		if c.State == StateCompleted {
			items = append(items, item(c.To, ItemTransferIn, c.From))
		}
		return items
	default:
		return nil
	}
}
