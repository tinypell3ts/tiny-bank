# 15. Build customers' feeds from events, through an inbox

- **Status:** Accepted
- **Date:** 2026-12-18

## Context

A customer wants to see what happened to their money: payments in, payments out, and the ones that failed. The transaction service has that, one transfer at a time, and announces every change as a `TransferChanged` event on Kafka ([ADR-0013](0013-announce-changes-through-a-transactional-outbox.md)). Something has to turn those into a list per account.

Constraints:

- Events arrive at least once, so the same one can come twice.
- The two sides of a transfer may not see the same things: why a payment failed is the payer's business, as it can say they couldn't afford it.
- One bad event mustn't stop every customer's feed, and a database outage mustn't lose any.
- Showing a feed must not slow down or depend on moving money.

## Decision

**The notification service keeps its own copy of each account's feed, built only from events, with an inbox table so each event counts once.**

- **The feed is a view.** One row per account and transfer, in the service's own database. The ledger stays the record of anyone's money, and a feed can be a moment behind.
- **An inbox.** Each event's `event_id` is saved in an `inbox` table in the same Postgres transaction as the feed change. Both commit or neither does, so a crash loses nothing, and a repeat finds its ID there and changes nothing. The consumer tells Kafka it's done only after that commit.
- **IDs are kept for eight days,** a day longer than Kafka keeps events, then pruned every hour.
- **An item only moves forward:** pending, then completed or failed. A late or repeated older event can't undo a finished one, even without the inbox.
- **Each side sees its own version.** The payer sees every state, with the reason for a failure. The payee sees a transfer only once it's completed. Nothing about a pending or failed payment is stored for the payee, and a database constraint checks that too.
- **Malformed events are skipped, everything else is retried.** An event that can never be applied (not a `TransferChanged`, an unknown kind or state, values Postgres refuses) is logged, counted and passed over. Any other failure, like the database being down, is tried again and holds its partition until it works.

Alternatives we didn't choose:

- **Ask the transaction service each time a feed is read:** no copy to keep, but feeds stop when it does, every app refresh adds load to the service that moves money, and the rule about who sees what would live there too.
- **Read the transaction service's database:** quick to build, but it ties two services to one set of tables ([one database per service](../../deploy/AGENTS.md)).
- **No inbox, only items that move forward:** enough for today's feed. But repeats couldn't be told from new events, and the first change that isn't safe to repeat, such as an unread count, would need the inbox anyway.
- **Kafka's exactly-once transactions:** they cover reading from Kafka and writing back to Kafka, not writing to Postgres.
- **A dead-letter topic for malformed events:** another topic to watch and empty. The event is still on the original topic for a week, and the log line gives its partition and offset.
- **Retry malformed events too:** nothing is ever skipped, but one bad event stops every feed on its partition until someone steps in.

## Consequences

- Feeds keep working while the transaction service is down, and money keeps moving while the notification service is down. It catches up when it's back.
- A skipped event is a change missing from a feed. `notification_transfer_events_total{result="skipped"}` should stay at 0, and the dashboard turns red if it doesn't.
- A new transfer state or kind must reach the notification service before the transaction service sends it. Otherwise those events are skipped, and fixing the code later doesn't bring them back without a replay.
- A lost feed can be rebuilt only from what Kafka still has, about a week, by moving the consumer group back to the start. Older history would have to come from the transaction service.
- Keeping events for longer than a week means keeping inbox IDs for longer too (`InboxKeep`).
- The inbox covers only what's in this database. A push notification can still go out twice, so sending one will need its own protection.
- The inbox lives in the notification service. If a second service consumes events, it moves to `pkg/`.

## Security

The service stores account IDs, amounts, states and failure codes: no names or other personal details, as events don't carry any. Keeping failed payments out of the payee's feed is a new control, listed in [docs/security.md](../security.md). Two known gaps there now reach feeds as well: with no sign-in, any pod can read any account's feed, and with no authentication on Kafka, a pod could write a fake event and have it shown. A fake one could mislead a customer but never change a balance, which comes from the ledger.
