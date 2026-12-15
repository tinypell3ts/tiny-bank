package ledger

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/monzo/terrors"

	"github.com/tinypell3ts/tiny-bank/pkg/db"
	"github.com/tinypell3ts/tiny-bank/pkg/funding"
	"github.com/tinypell3ts/tiny-bank/pkg/kit"
	"github.com/tinypell3ts/tiny-bank/pkg/money"
)

// Store posts journals and reads balances in the service's Postgres database.
//
// Every query passes values as parameters ($1, $2), never by building SQL
// from strings, so input can't change what a query does (SQL injection).
type Store struct {
	pool *pgxpool.Pool
	// split is the accounts split into more than one shard, and how many:
	// read from the database at most every splitRefresh, so a post needn't
	// ask. A pod that hasn't refreshed yet treats a newly split account as
	// one row, which is safe: money in goes to shard 0, and money out sees
	// only shard 0's balance, so it can refuse what it might have allowed,
	// never the other way round.
	mu          sync.Mutex
	split       map[uuid.UUID]int16
	splitReadAt time.Time
	refreshing  bool   // a post is rereading split now
	splits      uint64 // splits made on this pod, so a reread begun before one is dropped
	// pickShard picks which of n shards a post moves; randomShard, unless a
	// test needs to choose.
	pickShard func(n int16) int16
}

// NewStore returns a Store using pool. The schema must already be migrated.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, pickShard: randomShard}
}

// accountColumns is selected by every accounts query: balanceRow's columns,
// from its db tags, so the columns asked for and the fields they're read
// into are one list.
var accountColumns = db.Columns[balanceRow]()

// errAlreadyPosted rolls back a post whose idempotency key is already taken.
// It never leaves Post.
var errAlreadyPosted = errors.New("idempotency key already used")

// postValid moves the money in req, all of it or none of it, and returns the
// journal. created is false when req's key already has an answer: the
// journal posted with it (nothing moves again), or the refusal it got, as
// the same error.
//
// req must already be validated (NewJournal.Validate): its entries sorted and
// adding up to zero. It's unexported, so Service.Post, which validates and
// checks the accounts first, is the only way to post. Nothing can wire the
// Store in on its own and skip the checks.
//
// Two posts that share an account run one after the other: each locks the
// account rows it touches (SELECT ... FOR NO KEY UPDATE) until it commits. A
// split account (the funding accounts) has several rows, and a post locks
// only the one it picks, so posts to it run side by side. Every post locks
// in one order (lockAccounts), so two posts can't each hold a row the other
// needs and wait for ever (a deadlock).
func (s *Store) postValid(ctx context.Context, req NewJournal) (Journal, bool, error) {
	return s.decide(ctx, req, func(tx pgx.Tx) (Journal, error) { return s.insertJournal(ctx, tx, req) })
}

// refuse records refusal as the answer to req's key, unless the key already
// has one, which is returned instead. The Service calls it when an account
// check refuses req, so a later request with the same key can't post it.
func (s *Store) refuse(ctx context.Context, req NewJournal, refusal error) (Journal, bool, error) {
	return s.decide(ctx, req, func(pgx.Tx) (Journal, error) { return Journal{}, refusal })
}

// decide gives req's idempotency key its one final answer. Under a lock on
// the key, so posts with the same key run one at a time: if the key already
// has an answer (a journal, or a refusal), that's returned, created false.
// Otherwise post runs, in a savepoint; if it refuses req (keptRefusal), its
// writes are undone and the refusal is saved against the key instead, in the
// same transaction. So once a request with a key is refused, a later one
// can't post it, and once it's posted, a later one gets the journal. Any
// other error, such as the database failing, saves nothing: the key stays
// free for a retry.
func (s *Store) decide(ctx context.Context, req NewJournal, post func(pgx.Tx) (Journal, error)) (Journal, bool, error) {
	var (
		j       Journal
		created bool
		answer  error // the refusal the caller gets, if any
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// A transaction lock on a hash of the key: held until commit, and
		// taken before any account lock, so the order is always the same.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, req.IdempotencyKey); err != nil {
			return fmt.Errorf("lock idempotency key: %w", err)
		}
		prev, found, prevErr := answered(ctx, tx, req)
		if found {
			j, answer = prev, prevErr
			return nil
		}
		if prevErr != nil {
			return prevErr
		}

		var postErr error
		spErr := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: postErr rolls back only post's writes
			j, postErr = post(sp)
			return postErr
		})
		terr, kept := keptRefusal(postErr)
		switch {
		case kept:
			j, answer = Journal{}, postErr
			return insertRefusal(ctx, tx, req, terr)
		case postErr != nil:
			return postErr
		case spErr != nil: // the savepoint itself failed
			return spErr
		}
		created = true
		return nil
	})
	if errors.Is(err, errAlreadyPosted) {
		// Can't happen under the key lock, but if it does, the key's answer
		// is the journal posted with it.
		prev, found, prevErr := answered(ctx, s.pool, req)
		if !found && prevErr == nil {
			prevErr = errors.New("journal for a taken idempotency key not found")
		}
		return prev, false, wrap(prevErr)
	}
	if err != nil {
		return Journal{}, false, fmt.Errorf("post journal: %w", err)
	}
	if answer != nil {
		return Journal{}, false, wrap(answer)
	}
	return j, created, nil
}

func wrap(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("post journal: %w", err)
}

// keptRefusal reports whether err refuses the request for good, as a 4xx
// (kit.Refusal), and returns its terror to save against the key. A reused key
// isn't kept: it's about another request, not this one.
func keptRefusal(err error) (*terrors.Error, bool) {
	code, ok := kit.Refusal(err)
	var terr *terrors.Error
	if !ok || code == "precondition_failed.idempotency_key" || !errors.As(err, &terr) {
		return nil, false
	}
	return terr, true
}

func insertRefusal(ctx context.Context, tx pgx.Tx, req NewJournal, terr *terrors.Error) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO refusals (idempotency_key, request, code, message, request_id) VALUES ($1, $2, $3, $4, NULLIF($5, ''))`,
		req.IdempotencyKey, fingerprint(req), terr.Code, terr.Message, kit.RequestIDFrom(ctx)); err != nil {
		return fmt.Errorf("record refusal: %w", err)
	}
	return nil
}

// fingerprint identifies req's movement of money: a sha256 of its entries,
// which Validate has sorted, so the same request always has the same one.
func fingerprint(req NewJournal) string {
	h := sha256.New()
	for _, e := range req.Entries {
		_, _ = fmt.Fprintf(h, "%s %s %d\n", e.AccountID, e.Amount.Currency().Code(), e.Amount.Amount()) // a hash.Hash's Write never fails
	}
	return hex.EncodeToString(h.Sum(nil))
}

// querier runs queries: the pool, or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// insertJournal claims req's idempotency key, locks and checks its accounts,
// and writes the journal, inside postValid's transaction.
func (s *Store) insertJournal(ctx context.Context, tx pgx.Tx, req NewJournal) (Journal, error) {
	currency := req.Entries[0].Amount.Currency()
	j := Journal{IdempotencyKey: req.IdempotencyKey, Currency: currency, Entries: req.Entries}

	// Claim the key first. If another post holds it and hasn't committed,
	// this waits for it: if it commits, the key is taken (a retry); if it
	// rolls back, this post goes ahead. Either way the money moves once.
	err := tx.QueryRow(ctx,
		`INSERT INTO journals (idempotency_key, currency, request_id) VALUES ($1, $2, NULLIF($3, ''))
		 ON CONFLICT (idempotency_key) DO NOTHING RETURNING id, created_at`,
		req.IdempotencyKey, currency.Code(), kit.RequestIDFrom(ctx),
	).Scan(&j.ID, &j.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Journal{}, errAlreadyPosted
	}
	if err != nil {
		return Journal{}, fmt.Errorf("insert journal: %w", err)
	}

	slots, err := s.lockAccounts(ctx, tx, req.Entries)
	if err != nil {
		return Journal{}, err
	}

	var whole, sharded writes // new balances, for accounts and account_shards rows
	var moved writes          // entries, one per shard moved
	for i, e := range req.Entries {
		changes, err := move(e, slots[i])
		if err != nil {
			return Journal{}, err
		}
		for _, c := range changes {
			moved.add(e.AccountID, c.Shard, c.amount)
			if c.Shard == 0 {
				whole.add(e.AccountID, 0, c.after)
			} else {
				sharded.add(e.AccountID, c.Shard, c.after)
			}
		}
	}

	// Every check passed, so write the new balances and the entries. They go
	// in one round trip, so the locks are held for as short a time as possible.
	batch := &pgx.Batch{}
	batch.Queue(`UPDATE accounts AS a SET balance = v.balance
		FROM unnest($1::uuid[], $2::bigint[]) AS v (id, balance) WHERE a.id = v.id`, whole.ids, whole.balances)
	batch.Queue(`UPDATE account_shards AS s SET balance = v.balance
		FROM unnest($1::uuid[], $2::smallint[], $3::bigint[]) AS v (id, shard, balance)
		WHERE s.account_id = v.id AND s.shard = v.shard`, sharded.ids, sharded.shards, sharded.balances)
	batch.Queue(`INSERT INTO entries (journal_id, account_id, shard, amount)
		SELECT $1, v.id, v.shard, v.amount FROM unnest($2::uuid[], $3::smallint[], $4::bigint[]) AS v (id, shard, amount)`,
		j.ID, moved.ids, moved.shards, moved.balances)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return Journal{}, fmt.Errorf("write journal %s: %w", j.ID, err)
	}
	return j, nil
}

// change is what one entry does to one shard: amount moved, and the
// shard's balance after it.
type change struct {
	Shard  int16
	amount int64
	after  int64
}

// move works out what entry e does to the shards locked for it (slots): one
// shard, or, for money out of a split customer account, every shard, taken
// from in order until the amount is covered, so no shard goes negative.
func move(e Entry, slots []slot) ([]change, error) {
	total := money.New(0, e.Amount.Currency())
	for _, sl := range slots {
		if sl.Amount.Currency() != e.Amount.Currency() {
			return nil, errWrongCurrency(e.AccountID, sl.Amount.Currency())
		}
		var err error
		if total, err = total.Add(sl.Amount); err != nil {
			return nil, fmt.Errorf("account %s: %w", e.AccountID, err)
		}
	}
	after, err := total.Add(e.Amount)
	if err != nil {
		// The currencies match, so this is an overflow. Entries are capped
		// at money.MaxAmount, so a balance needs millions of huge journals to get
		// here: a fault, not one caller's mistake.
		return nil, fmt.Errorf("account %s: %w", e.AccountID, err)
	}
	if slots[0].Kind == KindCustomer && after.Amount() < 0 {
		return nil, errInsufficientFunds(e.AccountID)
	}
	if len(slots) == 1 {
		return []change{{slots[0].Shard, e.Amount.Amount(), after.Amount()}}, nil
	}
	var changes []change
	owed := -e.Amount.Amount() // money out: take it from the shards in turn
	for _, sl := range slots {
		take := min(sl.Amount.Amount(), owed)
		if take > 0 {
			changes = append(changes, change{sl.Shard, -take, sl.Amount.Amount() - take})
			owed -= take
		}
	}
	return changes, nil
}

// writes are new balances for one table's rows, as unnest's arrays.
type writes struct {
	shardKeys
	balances []int64
}

func (w *writes) add(id uuid.UUID, shard int16, balance int64) {
	w.ids, w.shards, w.balances = append(w.ids, id), append(w.shards, shard), append(w.balances, balance)
}

// slot is the shard an entry moves, and that shard's balance before it.
type slot struct {
	Balance
	Shard int16
}

// shardKeys are account_shards rows, as unnest's arrays.
type shardKeys struct {
	ids    []uuid.UUID
	shards []int16
}

// splitRefresh is how often a pod rereads which accounts are split.
const splitRefresh = 10 * time.Second

// splitAccounts returns the accounts split into shards, rereading them if
// they're older than splitRefresh.
func (s *Store) splitAccounts(ctx context.Context, q querier) (map[uuid.UUID]int16, error) {
	s.mu.Lock()
	split := s.split
	if split != nil && (s.refreshing || time.Since(s.splitReadAt) < splitRefresh) {
		s.mu.Unlock()
		return split, nil // fresh, or another post is rereading it: this one will do meanwhile
	}
	s.refreshing = true
	splits := s.splits
	s.mu.Unlock()

	// Read outside the lock, so other posts carry on with the last set
	// meanwhile (and the first posts, with no set yet, each read their own).
	read, err := readSplitAccounts(ctx, q)
	s.mu.Lock()
	s.refreshing = false
	// Keep it only if no split happened on this pod while it was read: one
	// that did may be missing from it, and the next post rereads instead.
	if err == nil && s.splits == splits {
		s.split, s.splitReadAt = read, time.Now()
	}
	s.mu.Unlock()
	return read, err
}

// readSplitAccounts reads the accounts split into shards, through the
// partial index accounts_split, so it stays quick however many accounts
// there are.
func readSplitAccounts(ctx context.Context, q querier) (map[uuid.UUID]int16, error) {
	rows, err := q.Query(ctx, `SELECT id, shards FROM accounts WHERE shards > 1`)
	if err != nil {
		return nil, fmt.Errorf("read split accounts: %w", err)
	}
	defer rows.Close()
	split := map[uuid.UUID]int16{}
	for rows.Next() {
		var id uuid.UUID
		var n int16
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("read split accounts: %w", err)
		}
		split[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read split accounts: %w", err)
	}
	return split, nil
}

// lockAccounts locks the shard of each account entries touch, creating a
// customer account for any the ledger hasn't seen, and returns their
// balances in the same order as entries.
//
// An account with one shard (most) is its row in accounts, as it always
// was. An account split into shards (the funding accounts) gets a shard
// picked at random for each post, so posts to it spread over its rows
// instead of all queueing for one. Only the shard picked is locked: a split
// account must never need all of them, so only accounts without a balance
// to check (funding accounts) may be split, which the database enforces
// (only_funding_accounts_split). A funding account's shard count is read
// once and kept; a customer account has one. Creating, locking and reading
// the rows all go in one round trip.
//
// Every post locks in the same order, accounts rows by ID and then
// account_shards rows by account and shard, so two posts that share rows
// always take their locks in the same order and can't deadlock: one waits
// for the other instead.
func (s *Store) lockAccounts(ctx context.Context, tx pgx.Tx, entries []Entry) ([][]slot, error) {
	split, err := s.splitAccounts(ctx, tx)
	if err != nil {
		return nil, err
	}
	var customers []uuid.UUID // rows to create if new
	var whole []uuid.UUID     // accounts rows to lock
	var picks shardKeys       // account_shards rows to lock, one picked per account
	var all []uuid.UUID       // accounts whose every account_shards row to lock
	picked := make([]int16, len(entries))
	everyShard := make([]bool, len(entries))
	for i, e := range entries {
		if !funding.Is(e.AccountID) {
			customers = append(customers, e.AccountID)
		}
		n := split[e.AccountID]
		switch {
		case n <= 1: // one row
			whole = append(whole, e.AccountID)
		case funding.Is(e.AccountID) || e.Amount.Amount() > 0: // no balance to check: one shard will do
			if picked[i] = s.pickShard(n); picked[i] == 0 {
				whole = append(whole, e.AccountID)
			} else {
				picks.ids, picks.shards = append(picks.ids, e.AccountID), append(picks.shards, picked[i])
			}
		default: // money out of a split customer account: its whole balance, every shard
			everyShard[i] = true
			whole, all = append(whole, e.AccountID), append(all, e.AccountID)
		}
	}

	// A customer account's row is created by its first journal, in the
	// journal's currency.
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO accounts (id, kind, currency)
		SELECT id, 'customer', $2 FROM unnest($1::uuid[]) AS id ORDER BY id
		ON CONFLICT (id) DO NOTHING`, customers, entries[0].Amount.Currency().Code())
	// FOR NO KEY UPDATE, not FOR UPDATE: it keeps every other post off these
	// rows just the same, but doesn't block the foreign-key check another
	// post's entries make against them. With FOR UPDATE, a deposit holding
	// the funding account's own row and waiting for a customer's would
	// deadlock with one holding that customer and checking the funding
	// account for its entries. (It's the lock an UPDATE of balance takes.)
	batch.Queue(`SELECT `+accountColumns+` FROM accounts WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, whole)
	// shardRow's columns, from two tables: db.Columns can't qualify them, so
	// they're listed here, and RowToStructByName still checks them by name.
	batch.Queue(`SELECT s.account_id AS id, a.kind, a.currency, s.balance, s.shard
		FROM account_shards s JOIN accounts a ON a.id = s.account_id
		WHERE (s.account_id, s.shard) IN (SELECT v.id, v.shard FROM unnest($1::uuid[], $2::smallint[]) AS v (id, shard))
		   OR s.account_id = ANY($3)
		ORDER BY s.account_id, s.shard FOR NO KEY UPDATE OF s`, picks.ids, picks.shards, all)
	results := tx.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }() // any error was already returned by Exec or Query
	if _, err := results.Exec(); err != nil {
		return nil, fmt.Errorf("create accounts: %w", err)
	}
	locked := map[slotKey]slot{}
	for _, scan := range []pgx.RowToFunc[slot]{scanWholeSlot, scanShardSlot} {
		rows, err := results.Query()
		if err != nil {
			return nil, fmt.Errorf("lock accounts: %w", err)
		}
		got, err := pgx.CollectRows(rows, scan)
		if err != nil {
			return nil, fmt.Errorf("lock accounts: %w", err)
		}
		for _, sl := range got {
			locked[slotKey{sl.AccountID, sl.Shard}] = sl
		}
	}

	slots := make([][]slot, len(entries))
	for i, e := range entries {
		if everyShard[i] { // its own row, then its shards in order
			for shard := int16(0); ; shard++ {
				sl, ok := locked[slotKey{e.AccountID, shard}]
				if !ok {
					break
				}
				slots[i] = append(slots[i], sl)
			}
			continue
		}
		sl, ok := locked[slotKey{e.AccountID, picked[i]}]
		if !ok { // the insert above creates every missing row, so this is a fault
			return nil, fmt.Errorf("lock accounts: no shard %d of account %s (were its shards reduced without restarting this pod?)", picked[i], e.AccountID)
		}
		slots[i] = []slot{sl}
	}
	return slots, nil
}

type slotKey struct {
	id    uuid.UUID
	shard int16
}

// shardRow is a row of account_shards with its account's kind and currency,
// read by column name, as balanceRow is.
type shardRow struct {
	balanceRow
	Shard int16 `db:"shard"`
}

func scanWholeSlot(row pgx.CollectableRow) (slot, error) {
	b, err := scanBalance(row)
	return slot{Balance: b}, err
}

func scanShardSlot(row pgx.CollectableRow) (slot, error) {
	r, err := pgx.RowToStructByName[shardRow](row)
	if err != nil {
		return slot{}, err
	}
	b, err := balanceFrom(r.balanceRow)
	return slot{Balance: b, Shard: r.Shard}, err
}

// randomShard picks one of n shards (at most 64) from a random byte. It
// only spreads load, so the slight bias when n doesn't divide 256 doesn't
// matter. crypto/rand is as easy as math/rand here, and needs no explaining
// to a security linter.
func randomShard(n int16) int16 {
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand doesn't fail on any supported platform
	}
	return int16(b[0]) % n
}

// answered returns the answer req's idempotency key already has, if any
// (found): the journal posted with it, or the refusal it got, as that terror.
// If the key was used for a different request, found is true and the error
// is errKeyReused. Journals are compared entry by entry (both are sorted by
// account ID), and refusals by the request's fingerprint.
func answered(ctx context.Context, q querier, req NewJournal) (j Journal, found bool, err error) {
	var (
		id                     *uuid.UUID
		request, code, message *string
	)
	err = q.QueryRow(ctx,
		`SELECT j.id, r.request, r.code, r.message FROM (SELECT $1::text AS key) k
		 LEFT JOIN journals j ON j.idempotency_key = k.key
		 LEFT JOIN refusals r ON r.idempotency_key = k.key`, req.IdempotencyKey).Scan(&id, &request, &code, &message)
	if err != nil {
		return Journal{}, false, fmt.Errorf("read answer for key: %w", err)
	}
	switch {
	case id != nil:
		if j, err = journal(ctx, q, *id); err != nil {
			return Journal{}, false, err
		}
		if !slices.Equal(j.Entries, req.Entries) {
			return Journal{}, true, errKeyReused()
		}
		return j, true, nil
	case request != nil:
		if *request != fingerprint(req) {
			return Journal{}, true, errKeyReused()
		}
		return Journal{}, true, &terrors.Error{Code: *code, Message: *message, Params: map[string]string{}}
	}
	return Journal{}, false, nil
}

// Journal returns the journal with id and its entries, or a terrors not_found.
func (s *Store) Journal(ctx context.Context, id uuid.UUID) (Journal, error) {
	return journal(ctx, s.pool, id)
}

func journal(ctx context.Context, q querier, id uuid.UUID) (Journal, error) {
	j := Journal{ID: id}
	var currency string
	err := q.QueryRow(ctx, `SELECT idempotency_key, currency, created_at FROM journals WHERE id = $1`, id).
		Scan(&j.IdempotencyKey, &currency, &j.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Journal{}, errJournalNotFound()
	}
	if err != nil {
		return Journal{}, fmt.Errorf("get journal: %w", err)
	}
	if j.Currency, err = money.ParseCurrency(currency); err != nil {
		// The tables only allow supported currencies, so this means they and
		// pkg/money have drifted apart. Fail loudly rather than guess.
		return Journal{}, fmt.Errorf("get journal %s: %w", id, err)
	}

	// Postgres orders uuids byte by byte, like uuid.UUID.Compare, so this is
	// the order Validate sorted them into. Money out of a split account can be
	// several rows, one per shard it came from; the journal's entry is their
	// sum, as it was posted.
	rows, err := q.Query(ctx, `SELECT account_id, sum(amount)::bigint FROM entries WHERE journal_id = $1
		GROUP BY account_id ORDER BY account_id`, id)
	if err != nil {
		return Journal{}, fmt.Errorf("get journal %s entries: %w", id, err)
	}
	j.Entries, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) {
		var (
			e      Entry
			amount int64
		)
		err := row.Scan(&e.AccountID, &amount)
		e.Amount = money.New(amount, j.Currency)
		return e, err
	})
	if err != nil {
		return Journal{}, fmt.Errorf("get journal %s entries: %w", id, err)
	}
	return j, nil
}

// Balance returns how much account id holds, or a terrors not_found if no
// journal has touched it yet.
func (s *Store) Balance(ctx context.Context, id uuid.UUID) (Balance, error) {
	// An account's balance is its own row (shard 0) plus any other shards,
	// read in one statement, so one snapshot, and added up with money.Add,
	// which never overflows quietly. The columns are balanceWithShards's,
	// listed by hand as they come from a subquery.
	r, err := db.QueryOne(ctx, s.pool, pgx.RowToStructByName[balanceWithShards],
		`SELECT a.id, a.kind, a.currency, a.balance,
		        array(SELECT s.balance FROM account_shards s WHERE s.account_id = a.id) AS shard_balances
		 FROM accounts a WHERE a.id = $1`, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Balance{}, errAccountNotFound()
	}
	if err != nil {
		return Balance{}, fmt.Errorf("get balance: %w", err)
	}
	b, err := balanceFrom(r.balanceRow)
	if err != nil {
		return Balance{}, err
	}
	for _, minor := range r.ShardBalances {
		if b.Amount, err = b.Amount.Add(money.New(minor, b.Amount.Currency())); err != nil {
			return Balance{}, fmt.Errorf("balance of account %s: %w", id, err)
		}
	}
	return b, nil
}

// balanceWithShards is an account's row and its other shards' balances.
type balanceWithShards struct {
	balanceRow
	ShardBalances []int64 `db:"shard_balances"`
}

// balanceRow is a row of accounts, read by column name
// (pgx.RowToStructByName), so the order of accountColumns doesn't matter and
// a missing or extra column is an error, never a silent mix-up.
type balanceRow struct {
	ID       uuid.UUID `db:"id"`
	Kind     string    `db:"kind"`
	Currency string    `db:"currency"`
	Amount   int64     `db:"balance"` // in minor units
}

func scanBalance(row pgx.CollectableRow) (Balance, error) {
	r, err := pgx.RowToStructByName[balanceRow](row)
	if err != nil {
		return Balance{}, err
	}
	return balanceFrom(r)
}

func balanceFrom(r balanceRow) (Balance, error) {
	c, err := money.ParseCurrency(r.Currency)
	if err != nil { // the tables and pkg/money have drifted apart, as in Journal
		return Balance{}, fmt.Errorf("stored account %s: %w", r.ID, err)
	}
	return Balance{AccountID: r.ID, Kind: Kind(r.Kind), Amount: money.New(r.Amount, c)}, nil
}

// The most shards an account may have (the accounts table checks it too).
const maxShards = 64

// Split splits account id into n shards, its own row included, and returns
// how many it has. Shards are only ever added: asking for the count it has
// changes nothing, and asking for fewer is a precondition_failed.shards.
// The account's row is locked while its shard rows are added, so posts to
// it wait a moment, and two splits of one account take turns. This pod uses
// the new shards at once; others within splitRefresh.
func (s *Store) Split(ctx context.Context, id uuid.UUID, n int32) (int32, error) {
	if n < 2 || n > maxShards {
		return 0, invalid("shards", fmt.Sprintf("shards must be from 2 to %d", maxShards))
	}
	var has int32
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT shards FROM accounts WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&has); err != nil {
			return err
		}
		if n < has {
			return terrors.PreconditionFailed("shards", fmt.Sprintf("account %s has %d shards, and shards are never taken away", id, has), nil)
		}
		if n == has {
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_shards (account_id, kind, shard)
			SELECT id, kind, g FROM accounts, generate_series($2::int, $3::int - 1) AS g WHERE id = $1`, id, has, n); err != nil {
			return fmt.Errorf("add shards: %w", err)
		}
		_, err := tx.Exec(ctx, `UPDATE accounts SET shards = $2 WHERE id = $1`, id, n)
		has = n
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errAccountNotFound()
	}
	if err != nil {
		return 0, fmt.Errorf("split account %s: %w", id, err)
	}
	s.mu.Lock()
	s.split = nil // reread on this pod's next post, and drop any reread already under way
	s.splits++
	s.mu.Unlock()
	return has, nil
}
