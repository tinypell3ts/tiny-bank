-- +goose Up
-- The events this service has handled, by their event_id. Kafka delivers at
-- least once, so an event can arrive again; its ID is saved in the same
-- transaction as what it changed, so a repeat finds it here and changes
-- nothing, and a crash before the commit saves neither.
CREATE TABLE inbox (
    event_id    uuid        PRIMARY KEY,
    received_at timestamptz NOT NULL DEFAULT now()
);
-- A repeat can only come from Kafka, which keeps events for a week, so older
-- IDs are pruned (Store.Prune), oldest first.
CREATE INDEX inbox_received ON inbox (received_at);

-- Each account's feed: one row per transfer it's in, as that account sees
-- it, kept up to date as the transfer's events arrive. It's a view built
-- from events, not the record of anyone's money: the ledger is.
CREATE TABLE feed_items (
    account_id     uuid        NOT NULL,
    transfer_id    uuid        NOT NULL,
    kind           text        NOT NULL CHECK (kind IN ('transfer_in', 'transfer_out', 'deposit')),
    -- The other account; NULL for a deposit, which comes from outside the bank.
    counterparty   uuid,
    -- Only the currencies pkg/money supports, like the other services' tables.
    currency       char(3)     NOT NULL CHECK (currency IN ('GBP', 'EUR', 'USD', 'JPY')),
    -- In minor units, always positive: kind says which way it went.
    amount         bigint      NOT NULL CHECK (amount BETWEEN 1 AND 1000000000000),
    state          text        NOT NULL CHECK (state IN ('pending', 'completed', 'failed')),
    failure_reason text,
    created_at     timestamptz NOT NULL, -- when the transfer was created
    updated_at     timestamptz NOT NULL, -- when it last changed, by its latest event
    PRIMARY KEY (account_id, transfer_id),

    -- The rules the Go code keeps, checked again here in case a bug doesn't.
    CONSTRAINT deposit_has_no_counterparty CHECK ((kind = 'deposit') = (counterparty IS NULL)),
    CONSTRAINT failed_has_reason CHECK ((state = 'failed') = (failure_reason IS NOT NULL)),
    -- The account money goes to sees it only once it has arrived, never
    -- pending or failed, so never why someone else's payment failed.
    CONSTRAINT transfer_in_is_completed CHECK (kind <> 'transfer_in' OR state = 'completed')
);

-- A feed is read newest first, a page at a time.
CREATE INDEX feed_items_newest ON feed_items (account_id, created_at DESC, transfer_id DESC);

-- +goose Down
DROP TABLE feed_items;
DROP TABLE inbox;
