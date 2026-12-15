-- +goose Up
-- Every ledger pod rereads which accounts are split every ten seconds. Only a
-- few are, so this index holds just them, and the read stays quick however
-- many accounts there are.
CREATE INDEX accounts_split ON accounts (id) WHERE shards > 1;

-- +goose Down
DROP INDEX accounts_split;
