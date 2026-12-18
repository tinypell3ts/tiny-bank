package notification

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tinypell3ts/tiny-bank/pkg/db"
	"github.com/tinypell3ts/tiny-bank/pkg/money"
)

// FeedLength is how many items a feed holds: the most recently created.
const FeedLength = 50

// InboxKeep is how long an event's ID stays in the inbox: a day longer than
// Kafka keeps events (a week), as a repeat can only come from Kafka.
const InboxKeep = 8 * 24 * time.Hour

// Store keeps the feeds and the inbox, in the service's Postgres database
// (its schema is migrations/, applied by db.Migrate when the service
// starts). Events arrive at least once, so each is applied in one
// transaction with its event ID saved in the inbox, and a repeat changes
// nothing. Every query passes values as parameters, never by building SQL
// from strings.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Store using pool. The schema must already be migrated.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Apply puts change into the feeds it belongs in (Change.Items), and saves
// its event ID in the inbox, in one transaction. applied is false if the
// inbox already had the event: it was handled before, so nothing changes.
//
// An event Change.Validate refuses, or whose values Postgres does, is an
// error wrapping ErrMalformed, and saves nothing: trying it again would fail
// the same way.
//
// A feed item only moves forward: a pending item becomes completed or
// failed, and a finished one never changes again. So an older event that
// arrives after a newer one, which Kafka's order per transfer should never
// allow, can't undo it either.
func (s *Store) Apply(ctx context.Context, change Change) (applied bool, err error) {
	if err := change.Validate(); err != nil {
		return false, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO inbox (event_id) VALUES ($1) ON CONFLICT DO NOTHING`, change.EventID)
		if err != nil || tag.RowsAffected() == 0 {
			return err // a repeat: leave everything as it is
		}
		applied = true
		batch := &pgx.Batch{}
		for _, it := range change.Items() {
			var counterparty *uuid.UUID // NULL for a deposit
			if it.Counterparty != uuid.Nil() {
				counterparty = &it.Counterparty
			}
			batch.Queue(`INSERT INTO feed_items AS f (account_id, transfer_id, kind, counterparty, currency, amount, state, failure_reason, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10)
				ON CONFLICT (account_id, transfer_id) DO UPDATE
				SET state = excluded.state, failure_reason = excluded.failure_reason, updated_at = excluded.updated_at
				WHERE f.state = 'pending' AND excluded.state <> 'pending'`,
				it.AccountID, it.TransferID, it.Kind, counterparty, it.Amount.Currency().Code(), it.Amount.Amount(),
				it.State, it.FailureReason, it.CreatedAt, it.UpdatedAt)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
	if refusesValues(err) {
		return false, fmt.Errorf("%w: apply event %s: %w", ErrMalformed, change.EventID, err)
	}
	if err != nil {
		return false, fmt.Errorf("apply event %s: %w", change.EventID, err)
	}
	return applied, nil
}

// refusesValues reports whether err is Postgres refusing the values it was
// given, which it always will: SQLSTATE class 22 (data it can't store, like
// text holding a NUL byte) or 23 (a broken constraint).
func refusesValues(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23"))
}

// Prune deletes the inbox's event IDs received before before, and returns
// how many. Run it with now minus InboxKeep: older IDs can't be repeated, so
// keeping them only grows the table.
func (s *Store) Prune(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM inbox WHERE received_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("prune inbox: %w", err)
	}
	return tag.RowsAffected(), nil
}

// itemColumns is selected by every feed query: itemRow's columns, from its
// db tags.
var itemColumns = db.Columns[itemRow]()

// Feed returns account's feed: its FeedLength most recently created items,
// newest first, and of two created at the same moment, the higher transfer
// ID first. An account the service has heard nothing about has an empty
// feed.
func (s *Store) Feed(ctx context.Context, account uuid.UUID) ([]Item, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+itemColumns+` FROM feed_items WHERE account_id = $1
		ORDER BY created_at DESC, transfer_id DESC LIMIT $2`, account, FeedLength)
	if err != nil {
		return nil, fmt.Errorf("read feed: %w", err)
	}
	items, err := pgx.CollectRows(rows, scanItem)
	if err != nil {
		return nil, fmt.Errorf("read feed: %w", err)
	}
	return items, nil
}

// itemRow is a row of feed_items, read by column name
// (pgx.RowToStructByName), so two columns of the same type can't land in
// each other's fields.
type itemRow struct {
	AccountID     uuid.UUID  `db:"account_id"`
	TransferID    uuid.UUID  `db:"transfer_id"`
	Kind          string     `db:"kind"`
	Counterparty  *uuid.UUID `db:"counterparty"` // NULL for a deposit
	Currency      string     `db:"currency"`
	Amount        int64      `db:"amount"`
	State         string     `db:"state"`
	FailureReason *string    `db:"failure_reason"`
	CreatedAt     time.Time  `db:"created_at"`
	UpdatedAt     time.Time  `db:"updated_at"`
}

// scanItem reads one row by column name (itemRow) into an Item.
func scanItem(row pgx.CollectableRow) (Item, error) {
	r, err := pgx.RowToStructByName[itemRow](row)
	if err != nil {
		return Item{}, err
	}
	c, err := money.ParseCurrency(r.Currency)
	if err != nil { // the table and pkg/money have drifted apart: fail loudly rather than guess
		return Item{}, fmt.Errorf("stored feed item %s: %w", r.TransferID, err)
	}
	it := Item{
		AccountID: r.AccountID, TransferID: r.TransferID, Kind: ItemKind(r.Kind),
		Amount: money.New(r.Amount, c), State: State(r.State),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	if r.Counterparty != nil {
		it.Counterparty = *r.Counterparty
	}
	if r.FailureReason != nil {
		it.FailureReason = *r.FailureReason
	}
	return it, nil
}
