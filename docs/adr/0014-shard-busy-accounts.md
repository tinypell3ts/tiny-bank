# 14. Split busy accounts into shards, so payments into them don't queue for one row

- **Status:** Accepted
- **Date:** 2026-12-15

## Context

Every post locks the rows of the accounts it touches, checks the new balances and writes them, then commits ([ADR-0009](0009-record-money-as-double-entry-journals-with-locked-balances.md)). Posts that share an account take turns, so one account can take only as many posts a second as fit, one after another, into the time each holds its lock. Most accounts are quiet, but two kinds aren't:

- **A funding account** takes part in every deposit in its currency.
- **A big merchant** is paid all day, by many customers at once.

We measured it with the load tool (`make load-journals`) on a local kind cluster: 30 seconds at up to 200 requests in flight, with no retries.

| Load | Journals a second | p99 |
|---|---|---|
| Spread over 1,000 accounts | 2,394 | 146ms |
| Spread over 10 accounts | 1,515 | 262ms |
| Every transfer into one account (`-hot into`) | 1,083 | 263ms |
| Every journal a deposit (`-hot deposits`) | 1,000 | 320ms |

A hot account cut throughput to under half. Constraints on the fix:

- **A customer account never goes negative**, however many posts race on it.
- **A post stays one transaction**: all of it or none of it, idempotent, and its answer is final. A caller isn't told "accepted" and left to find out later.
- **An account's balance equals the sum of its entries**, and callers still see one balance per account.
- **Acknowledged money moves are never lost** in a crash, so durability isn't traded for speed.
- **It rolls out while the old code runs** (expand, then contract).

## Decision

**A busy account can be split into shards: rows of its own balance, which add up to the account's balance. Money in goes to one shard picked at random, so payments into the account run side by side instead of queueing for one row.**

- **Shards.** `accounts.shards` says how many an account has: 1 unless split, at most 64. Shard 0 is the account's own row in `accounts`, as before, and shards 1 and up are rows in `account_shards`. Each entry records which shard it moved, and each shard's balance equals the sum of its entries. A balance read adds the shards up, in one statement, so from one snapshot.
- **Which accounts.** The funding accounts are split into 8 by a migration. Any account, usually a customer's such as a merchant, can be split, or given more shards, with `POST /accounts/:id/shards`, which only adds shards (asking for fewer is a 412, `precondition_failed.shards`), so a shard that holds money is never taken away.
- **Money in picks one shard.** A payment into a split account, and every entry on a funding account (which has no balance to check), locks only the shard it picks, at random. Two payments into a merchant with 8 shards wait for each other only if they pick the same one.
- **Money out takes from every shard.** Money out of a split customer account locks all of its shards, checks their total, and takes from shard 0 upwards until it's covered, so no shard goes negative. The database backs this up: `customer_shard_not_negative` on every shard, and a foreign key on `(account_id, kind)` so a shard always knows its account is a customer's.
- **One lock order.** Every post locks `accounts` rows by ID, then `account_shards` rows by account and shard, so two posts that share rows can't deadlock. The locks are `FOR NO KEY UPDATE`, not `FOR UPDATE`: a post that picked a funding shard still inserts entries naming the funding account, and their foreign key makes Postgres take a `KEY SHARE` lock on the funding row. `FOR UPDATE` on that row blocks it, so a deposit on shard 0 and one on another shard could each wait for the other, and the race test deadlocked until we changed it.
- **Each pod knows which accounts are split.** Reading shard counts on every post cost a round trip and slowed every post (spread over 1,000 accounts fell to 1,849 a second), so each pod keeps the set of split accounts in memory. It rereads it at most every 10 seconds, through a partial index (`accounts_split`), so the read stays quick however many accounts there are, and other posts carry on with the last set meanwhile. A split on the pod itself clears the set at once.
- **A pod that hasn't seen a split is only cautious.** It treats the account as one row: money in goes to shard 0, and money out sees only shard 0's balance. So for up to 10 seconds it may refuse a payment the account could afford, but it can never overdraw it, and nothing is lost.

Measured the same way as above:

| Load | Before | Split | Change |
|---|---|---|---|
| Every deposit, funding split into 8 | 1,000 (p99 320ms) | 1,799 and 1,988 (p99 220 and 193ms) | about +85% |
| Every transfer into one account, 10 accounts, split into 8 | 893 and 939 | 1,473 to 1,550 (p99 253 to 279ms) | about +65% |
| Every transfer into one account, 100 payers, split into 8, run back to back | 918 (p99 398ms) | 1,517 (p99 308ms) | +65% |
| The same, other runs | 966 and 683 | 1,924 (8 shards), 2,189 (16 shards) | up to about 2× |

With 10 accounts, the 9 payers are busy rows too, which caps the gain. With more payers, 16 shards reach about 90% of what the ledger manages with the load spread over 1,000 accounts. Past that, the likely limit is the database's overall commit rate rather than the hot row, though we haven't measured that directly.

Alternatives we didn't choose:

- **Credits without a check:** add to the funding row (`balance = balance + $1`) without locking it first, as it has no overdraft rule. Measured flat (917 to 1,096 a second, against 1,000): the update still locks the row until the commit, and the commit is most of the time a post holds it. Dropped.
- **A single writer per account, through Kafka:** post through a topic keyed by account, so one consumer applies an account's posts in order and could batch many into one commit. It could beat shards on one account, but a post would become asynchronous: callers get "accepted", not "posted", and the transaction service, the idempotency rules and every test would change to suit. Worth revisiting if one account outgrows 64 shards.
- **Commit without waiting for the disk** (`synchronous_commit = off`) or batching commits across requests: faster on every account, but a crash can lose money moves the caller was told had happened. Not acceptable for a ledger.
- **Optimistic concurrency or `SERIALIZABLE`:** already turned down in ADR-0009. On a hot account nearly every post would conflict and retry, which is slower than queueing.
- **Splitting automatically when an account gets busy:** more to build and tune, and choosing which merchants to split is an operator's call for now. The endpoint is what an automatic splitter would call later.

## Consequences

- Payments into a busy account scale with its shards, up to about what the ledger manages on spread-out load.
- Money out of a split account is no faster: it locks every shard, so it waits for whichever payments in hold them. Splitting suits an account paid much more often than it pays out, like a merchant, and not one that pays out as often as it's paid.
- A journal may have several entries for one account (money out of a split account takes from several shards). Reading a journal adds them up per account, so callers still see one entry per account.
- Shards can't be merged back: that means moving their balances, and every pod must have stopped using them first. There's no endpoint for it.
- For up to 10 seconds after a split, other pods keep using the account's own row only: slower, and money out may be refused, but never wrong.
- The funding accounts start with 8 shards from the migration. More can be added through the endpoint like any account's, never fewer.

## Security

Splitting changes how a balance is stored, never how much it is, and a customer's shards are each kept from going negative by the database, as their account's own row is. `POST /accounts/:id/shards` is a new way in, open to any pod in the cluster like the rest of the ledger, as there's no sign-in yet. A caller could split any account, which can't be undone, only added to: it makes that account's money out lock more rows, but moves no money. That's recorded in the no-sign-in gap in [docs/security.md](../security.md), with the row-lock control updated for shards. No new secrets or personal data are stored.
