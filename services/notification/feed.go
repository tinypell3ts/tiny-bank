// Package notification is the notification service: it reads the
// transaction service's events and keeps each account's feed, the list of
// money moving in and out of it that a customer sees in their app.
//
// The feed is a view built from events, not the record of anyone's money:
// the ledger is. Events arrive at least once, so each is applied in one
// transaction with its event ID saved in an inbox, and a repeat changes
// nothing. Its Postgres schema lives in migrations/, applied by db.Migrate
// when the service starts.
package notification

import (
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
// account's own, so it's seen in every state.
func (c Change) Items() []Item {
	item := func(account uuid.UUID, kind ItemKind, counterparty uuid.UUID) Item {
		return Item{
			AccountID: account, TransferID: c.TransferID, Kind: kind, Counterparty: counterparty,
			Amount: c.Amount, State: c.State, FailureReason: c.FailureReason,
			CreatedAt: c.CreatedAt, UpdatedAt: c.OccurredAt,
		}
	}
	if c.Kind == TransferDeposit {
		return []Item{item(c.To, ItemDeposit, uuid.Nil())}
	}
	items := []Item{item(c.From, ItemTransferOut, c.To)}
	if c.State == StateCompleted {
		items = append(items, item(c.To, ItemTransferIn, c.From))
	}
	return items
}
