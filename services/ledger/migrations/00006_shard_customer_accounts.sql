-- +goose Up
-- Customer accounts may be split into shards too, so a busy one (a merchant
-- that's paid all day) doesn't queue every payment for one row. Money in goes
-- to one shard; money out takes from all of them, and no shard may go
-- negative, so the account as a whole never does either.
ALTER TABLE accounts DROP CONSTRAINT only_funding_accounts_split;

-- Each shard knows its account's kind, so the database can keep a customer's
-- shards from going negative, as customer_balance_not_negative does for its
-- own row. The foreign key on (id, kind) keeps the two from disagreeing.
ALTER TABLE accounts ADD CONSTRAINT accounts_id_kind_key UNIQUE (id, kind);
ALTER TABLE account_shards ADD COLUMN kind text NOT NULL DEFAULT 'funding';
ALTER TABLE account_shards ALTER COLUMN kind DROP DEFAULT;
ALTER TABLE account_shards ADD CONSTRAINT account_shards_account_kind
    FOREIGN KEY (account_id, kind) REFERENCES accounts (id, kind);
ALTER TABLE account_shards ADD CONSTRAINT customer_shard_not_negative CHECK (kind = 'funding' OR balance >= 0);

-- Money taken from a split account can come from several of its shards in
-- one journal: an entry for each shard it moved.
ALTER TABLE entries DROP CONSTRAINT entries_pkey;
ALTER TABLE entries ADD PRIMARY KEY (journal_id, account_id, shard);

-- +goose Down
ALTER TABLE entries DROP CONSTRAINT entries_pkey;
ALTER TABLE entries ADD PRIMARY KEY (journal_id, account_id);
ALTER TABLE account_shards DROP CONSTRAINT customer_shard_not_negative;
ALTER TABLE account_shards DROP CONSTRAINT account_shards_account_kind;
ALTER TABLE account_shards DROP COLUMN kind;
ALTER TABLE accounts DROP CONSTRAINT accounts_id_kind_key;
ALTER TABLE accounts ADD CONSTRAINT only_funding_accounts_split CHECK (kind = 'funding' OR shards = 1);
