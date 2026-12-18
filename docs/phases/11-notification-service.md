# Phase 11 — Notification service

## What we built

- **The feed contract** ([notification.proto](../../proto/notification/v1/notification.proto)): `GET /accounts/:id/feed`, an account's 50 most recent transfers and deposits, newest first, on `localhost:8084` under `make dev`.
- **The feed rules** ([feed.go](../../services/notification/feed.go)): what one event means for each account. The payer sees every state, and why a payment failed. The payee sees a payment only once it has arrived.
- **The store** ([store.go](../../services/notification/store.go)): applies an event and saves its ID in an inbox, in one transaction, so a repeat changes nothing. Old IDs are pruned every hour. The design and the alternatives are in [ADR-0015](../adr/0015-build-feeds-from-events-through-an-inbox.md).
- **The event handler** ([events.go](../../services/notification/events.go)): the first consumer of `TransferChanged`. It skips, logs and counts an event no feed could show, and retries anything else.
- **Consumer lag** ([lag.go](../../pkg/kafka/lag.go)): `kafka_consumer_lag_seconds`, for every service that uses `kafka.Consume`.
- **Its deployment** ([notification.yaml](../../deploy/values/notification.yaml)) and a dashboard, [tiny-bank / Notifications](../../deploy/monitoring/dashboards/tiny-bank-notification.json): how far behind feeds are, and what became of each event.

**What waits for later.** The service shows a feed but doesn't send push notifications. Anyone who can reach it can read any feed until sign-in arrives in Phase 12. Alerts on lag and skipped events come in Phase 13, with Kafka's authentication.

## Concepts

```mermaid
sequenceDiagram
    participant K as Kafka
    participant N as notification service
    participant DB as notification-db
    participant C as Client
    K->>N: TransferChanged (event_id 7)
    N->>DB: BEGIN · INSERT inbox 7 · upsert feed_items · COMMIT
    N->>K: commit the offset
    K->>N: TransferChanged (event_id 7) again
    N->>DB: INSERT inbox 7: already there, change nothing
    N->>K: commit the offset
    C->>N: GET /accounts/:id/feed
    N->>DB: SELECT feed_items
    N-->>C: the feed
```

- **The inbox, the outbox's other half.** The outbox makes sure an event is sent at least once. The inbox makes sure it counts only once. It's like a clerk who stamps each delivery slip's number in a book as they shelve the goods: if the same slip turns up again, the number is already there, and nothing is shelved twice. The stamp and the shelving are one Postgres transaction, so a crash can't leave one without the other.
- **A view built from events.** The feed is a copy, shaped for one question: "what happened on my account?" The transaction service keeps one row per transfer; the feed keeps one per account it touches. Reading a feed never bothers the services that move money. The price is **eventual consistency**: a feed is a moment behind, so it must never be used to decide whether someone can afford something.
- **Two sides, two stories.** If Alice's payment to Bob fails because she has too little money, Bob isn't told: it would reveal her finances. The safest way to keep something from a caller is not to store it under their account at all, so Bob's feed has no row, rather than a row someone must remember to hide.
- **Poison messages.** A partition is read in order, so an event that fails every time blocks everything behind it. Retrying is right when the failure can pass (the database is down) and wrong when it can't (the event makes no sense). So the handler asks one question of each failure: could this ever work? If not, it skips the event, loudly.
- **Lag as time, not a count.** "Forty messages behind" may be nothing or an outage. "Feeds are five minutes behind" means the same on any day. And no lag figure at all is bad news too: nobody is reading.

## How to verify

```bash
make check
```

```bash
make test-integration
```

This needs Docker. The store's tests run against Postgres: a repeat changes nothing, a finished item never goes back, a failed write saves nothing. `TestFeedsFollowTransferEvents` runs the whole service against Postgres and an in-memory Kafka.

With `make dev` running, open two accounts:

```bash
ALICE=$(curl -s -X POST localhost:8081/accounts -H 'Content-Type: application/json' -d '{"customer_id":"c0ffee00-0000-4000-8000-000000000001","holder_name":"Alice","currency":"GBP"}' | jq -r .id); echo $ALICE
```

```bash
BOB=$(curl -s -X POST localhost:8081/accounts -H 'Content-Type: application/json' -d '{"customer_id":"c0ffee00-0000-4000-8000-000000000002","holder_name":"Bob","currency":"GBP"}' | jq -r .id); echo $BOB
```

Give Alice £10, then have her send Bob £3, and £50 she doesn't have:

```bash
curl -s -X POST localhost:8083/deposits -H 'Content-Type: application/json' -d "{\"idempotency_key\":\"feed-$ALICE\",\"account_id\":\"$ALICE\",\"currency\":\"GBP\",\"amount\":1000}" | jq .state
```

```bash
for AMOUNT in 300 5000; do curl -s -X POST localhost:8083/transfers -H 'Content-Type: application/json' -d "{\"idempotency_key\":\"feed-$AMOUNT-$ALICE\",\"from_account_id\":\"$ALICE\",\"to_account_id\":\"$BOB\",\"currency\":\"GBP\",\"amount\":$AMOUNT}" | jq .state; done
```

Alice sees all three, and why the £50 failed. Bob sees only the £3:

```bash
for ID in $ALICE $BOB; do curl -s localhost:8084/accounts/$ID/feed | jq -c '.items[] | [.kind, .state, .amount, .failure_reason]'; echo; done
```

**Catching up.** Stop the notification service, and pay Bob while it's away. The payment completes as usual:

```bash
kubectl --context kind-tiny-bank scale deploy/notification --replicas=0
```

```bash
curl -s -X POST localhost:8083/transfers -H 'Content-Type: application/json' -d "{\"idempotency_key\":\"feed-away-$ALICE\",\"from_account_id\":\"$ALICE\",\"to_account_id\":\"$BOB\",\"currency\":\"GBP\",\"amount\":200}" | jq .state
```

Start it again, and a few seconds after it's ready the £2 is in Bob's feed:

```bash
kubectl --context kind-tiny-bank scale deploy/notification --replicas=1
```

**Every event twice.** Stop it again, wait until its pod is gone (Kafka refuses to move a group that's still reading), and move the group back to the oldest event:

```bash
kubectl --context kind-tiny-bank scale deploy/notification --replicas=0
```

```bash
kubectl --context kind-tiny-bank wait --for=delete pod -l app.kubernetes.io/name=notification --timeout=60s
```

```bash
kubectl --context kind-tiny-bank -n kafka exec tiny-bank-dual-role-0 -- /opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 --group notification --topic transaction.transfers --reset-offsets --to-earliest --execute
```

```bash
kubectl --context kind-tiny-bank scale deploy/notification --replicas=1
```

It reads everything again, and the inbox recognises it all: `repeat` goes up, `applied` stays at 0, and the feeds are the same as before.

```bash
curl -s localhost:8084/metrics | grep '^notification_transfer_events_total'
```

With an empty database, the same steps refill the feeds from whatever Kafka still has.
