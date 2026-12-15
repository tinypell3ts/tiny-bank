# Phase 10.5 — Hot accounts

## What we built

- **A hot mode for the load tool** ([main.go](../../tools/journalload/main.go)): `-hot into` sends every transfer into one account, and `-hot deposits` makes every journal a deposit from the funding account. `-shards N` splits the account that `-hot into` pays first. Together they measure one busy account against the same load spread out.
- **Sharded accounts in the ledger** ([store.go](../../services/ledger/store.go)). The design, the measurements and the alternatives are in [ADR-0014](../adr/0014-shard-busy-accounts.md).
  - An account can have several rows of balance, its shards, which add up to its balance. Shard 0 is its row in `accounts`; the others are in `account_shards` ([00004](../../services/ledger/migrations/00004_shard_accounts.sql), [00006](../../services/ledger/migrations/00006_shard_customer_accounts.sql)).
  - Money in, and every funding entry, locks one shard picked at random. Money out of a split customer account locks every shard and takes from them in turn, so none goes negative. The database checks that too (`customer_shard_not_negative`).
  - Each entry records its shard. A balance read and a journal read add the shards up, so callers still see one balance and one entry per account.
  - Each pod keeps the set of split accounts in memory and rereads it at most every 10 seconds, through a partial index ([00007](../../services/ledger/migrations/00007_index_split_accounts.sql)).
- **The funding accounts are split into 8 shards** by migration.
- **`POST /accounts/:id/shards`** ([ledger.proto](../../proto/ledger/v1/ledger.proto), [http.go](../../services/ledger/http.go)) splits an account, usually a customer's such as a merchant, or gives it more shards (the funding accounts too). It only adds shards: asking for fewer than it has is a 412 (`precondition_failed.shards`), and the same number again changes nothing.
- **Lock spans name the lock** ([tracing.go](../../pkg/db/tracing.go)): `SELECT accounts FOR NO KEY UPDATE`, so a long wait in Jaeger says which rows it waited for.

**Tried and dropped.** Locking the funding row later (adding to it without reading it first, as it has no overdraft rule) measured flat, so it isn't kept. A single writer per account through Kafka wasn't built: it would make posting asynchronous. Both are in the ADR.

## Concepts

```mermaid
flowchart LR
    subgraph before[One row]
        p1[payment] & p2[payment] & p3[payment] -->|queue| m[(merchant<br/>£900)]
    end
    subgraph after[Split into 3]
        q1[payment] --> s0[(shard 0<br/>£300)]
        q2[payment] --> s1[(shard 1<br/>£250)]
        q3[payment] --> s2[(shard 2<br/>£350)]
        out[refund] -.->|locks all three,<br/>checks £900| s0 & s1 & s2
    end
```

- **A hot account.** Each post holds its accounts' row locks from the moment it reads them until it commits, so posts to one account go one at a time, like customers queueing at one till. Most accounts are quiet and never queue. A funding account (in every deposit) or a big merchant (paid all day) has a queue all the time, and the queue, not the database, sets how fast it can be paid. Spread over 1,000 accounts the ledger posted 2,394 journals a second; with every transfer into one account, 1,083.
- **Shards are more tills.** Split the merchant into 8 rows and a payment picks one at random, so 8 payments go through at once, and two only queue if they pick the same till. The balance is the sum of the tills. Paying in can't take a till below zero, so any till will do.
- **Paying out counts every till.** A refund from the merchant has to know the merchant can afford it, and the money may be spread across every till. So it locks them all, checks the total, and takes from till 0 upwards until it's covered, never leaving one below zero. That's no faster than one till, so shards suit an account paid much more often than it pays out.
- **Locks in one order.** A post that locks several rows always takes them in the same order: `accounts` by ID, then shards by account and shard. Two posts that share rows then queue, instead of each holding one the other needs. The locks are `FOR NO KEY UPDATE`: a post that picked a funding shard still inserts entries naming the funding account, and their foreign key makes Postgres lock the funding row in `KEY SHARE` mode. `FOR UPDATE` blocks that and `FOR NO KEY UPDATE` doesn't, and the race test deadlocked until we switched.
- **A stale view must only be cautious.** Every pod caches which accounts are split, for up to 10 seconds. A pod that hasn't seen a split treats the account as one row: it pays in to shard 0 and sees only shard 0's balance for money out. It might refuse a refund the merchant could afford, but it can't overdraw it. When a cache can be stale, make sure stale means "slower" or "says no", never "says yes wrongly".
- **Measure, then change one thing.** Every idea was measured with the same settings, back to back. Locking the funding row later sounded faster, measured flat, and was dropped. Reading shard counts on every post looked harmless and cost nearly a quarter of the throughput even of quiet accounts, so they're cached. With shards, a hot account gets close to the ledger's speed on spread-out load; past that, the likely limit is how many commits a second the database can make, though we haven't measured that directly.

TypeScript comparison: it's like sharding a counter in Redis (`INCRBY counter:{0..7}`) so writers don't all hit one key, and summing the keys to read it. The difference is that a bank's counter has a floor at zero, so taking money out has to look at every key at once.

## How to verify

```bash
make check
```

```bash
make test-integration
```

This needs Docker. The ledger's tests post into and out of split accounts concurrently and check that no shard goes negative, that balances equal entries, that a pod that hasn't seen a split only refuses more, that a reread that began before a split doesn't undo it, and that deposits on the funding row and on a shard don't deadlock.

With `make dev` running, measure a busy merchant, unsplit and then split into 8, back to back. Each run opens its own accounts, and `-fund` gives each payer £1m, as nothing pays them back and the default £200 would run out within seconds:

```bash
make load-journals RATE=3000 DURATION=30s ARGS="-hot into -accounts 100 -fund 100000000 -max-in-flight 200 -retries 0"
```

```bash
make load-journals RATE=3000 DURATION=30s ARGS="-hot into -accounts 100 -fund 100000000 -max-in-flight 200 -retries 0 -shards 8"
```

On a laptop the split run posts roughly 1.5 to 2 times as many journals a second, with a lower p99. Numbers vary from run to run, so compare runs made one after the other.

Split an account by hand, and see that its balance doesn't change:

```bash
ALICE=$(curl -s -X POST localhost:8081/accounts -H 'Content-Type: application/json' -d '{"customer_id":"c0ffee00-0000-4000-8000-000000000001","holder_name":"Alice","currency":"GBP"}' | jq -r .id); echo $ALICE
```

```bash
curl -s -X POST localhost:8083/deposits -H 'Content-Type: application/json' -d "{\"idempotency_key\":\"shards-$ALICE\",\"account_id\":\"$ALICE\",\"currency\":\"GBP\",\"amount\":1000}" | jq .state
```

```bash
curl -s -X POST localhost:8082/accounts/$ALICE/shards -H 'Content-Type: application/json' -d '{"shards":4}'
```

```bash
curl -s localhost:8082/accounts/$ALICE/balance
```

The split answers `{"account_id":"…","shards":4}`, and the balance is still 1000. Asking for 2 shards now is a 412, `precondition_failed.shards`. The new shards are rows in the ledger's database, empty until money arrives:

```bash
kubectl --context kind-tiny-bank exec ledger-db-1 -c postgres -- psql app -c "SELECT shard, balance FROM account_shards WHERE account_id = '$ALICE' ORDER BY shard"
```

In Jaeger at [localhost:16686](http://localhost:16686), a ledger `POST /journals` shows its locks as `BATCH INSERT accounts, SELECT accounts FOR NO KEY UPDATE, SELECT account_shards FOR NO KEY UPDATE`. During a hot run, that span is where a post waits for its turn: compare it in an unsplit run and a split one.
