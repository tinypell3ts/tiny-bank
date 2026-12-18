//go:build integration

package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tinypell3ts/tiny-bank/pkg/db/dbtest"
	"github.com/tinypell3ts/tiny-bank/pkg/kafka"
	"github.com/tinypell3ts/tiny-bank/pkg/kafka/kafkatest"
	"github.com/tinypell3ts/tiny-bank/pkg/kit/kittest"
	notificationv1 "github.com/tinypell3ts/tiny-bank/proto/notification/v1"
	transactionv1 "github.com/tinypell3ts/tiny-bank/proto/transaction/v1"
)

// service runs the real notification service on Postgres and an in-memory
// Kafka, and returns its URL and a client to send events with.
func service(t *testing.T) (string, *kittest.Logs, *kgo.Client) {
	t.Helper()
	brokers := kafkatest.Cluster(t, 3, kafka.TransfersTopic)
	producer, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(producer.Close)
	base, logs := kittest.Start(t, run, map[string]string{
		"DATABASE_URL": dbtest.Database(t), "KAFKA_BROKERS": strings.Join(brokers, ","),
	})
	return base, logs, producer
}

// send publishes events as the transaction service does: binary protobuf,
// keyed by the transfer's ID.
func send(t *testing.T, producer *kgo.Client, events ...*transactionv1.TransferChanged) {
	t.Helper()
	for _, ev := range events {
		b, err := proto.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		r := &kgo.Record{Topic: kafka.TransfersTopic, Key: []byte(ev.GetTransfer().GetId()), Value: b}
		if err := producer.ProduceSync(t.Context(), r).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

// changed is the event for transfer t, now in state.
func changed(t *transactionv1.Transfer, state transactionv1.TransferState) *transactionv1.TransferChanged {
	t = proto.CloneOf(t)
	t.State = state
	return &transactionv1.TransferChanged{EventId: uuid.New().String(), OccurredAt: timestamppb.Now(), Transfer: t}
}

// completedFeedOf waits until account's feed is n completed items, and
// returns it. (Events on different partitions arrive in any order.)
func completedFeedOf(t *testing.T, base, account string, n int) []*notificationv1.FeedItem {
	t.Helper()
	var feed notificationv1.Feed
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		status, body := kittest.Get(t, base+"/accounts/"+account+"/feed")
		if status != http.StatusOK || protojson.Unmarshal([]byte(body), &feed) != nil {
			t.Fatalf("GET feed = %d %s", status, body)
		}
		completed := 0
		for _, it := range feed.GetItems() {
			if it.GetState() == notificationv1.FeedItemState_FEED_ITEM_STATE_COMPLETED {
				completed++
			}
		}
		if len(feed.GetItems()) == n && completed == n {
			return feed.GetItems()
		}
	}
	t.Fatalf("feed of %s = %v, want %d completed items", account, &feed, n)
	return nil
}

// TestFeedsFollowTransferEvents runs the real service: it migrates, reads
// the transaction service's events from Kafka, skips one it can't show
// without holding up the rest, and serves each account its own view.
func TestFeedsFollowTransferEvents(t *testing.T) {
	base, logs, producer := service(t)
	if !strings.Contains(logs.String(), `"applied":["00001_create_feed.sql"]`) {
		t.Errorf("expected the migration to be logged, got:\n%s", logs)
	}
	alice, bob := uuid.New().String(), uuid.New().String()
	now := timestamppb.Now()
	deposit := &transactionv1.Transfer{
		Id: uuid.New().String(), Kind: transactionv1.TransferKind_TRANSFER_KIND_DEPOSIT,
		ToAccountId: alice, Currency: "GBP", Amount: 1000, CreatedAt: now,
	}
	pay := &transactionv1.Transfer{
		Id: uuid.New().String(), Kind: transactionv1.TransferKind_TRANSFER_KIND_TRANSFER,
		FromAccountId: alice, ToAccountId: bob, Currency: "GBP", Amount: 300, CreatedAt: now,
	}
	// A state this service doesn't know, on the payment's partition (its
	// key), ahead of the payment's own events: if it were retried, they'd
	// never arrive.
	malformed := changed(pay, 99)
	done := changed(pay, transactionv1.TransferState_TRANSFER_STATE_COMPLETED)
	send(t, producer,
		changed(deposit, transactionv1.TransferState_TRANSFER_STATE_PENDING),
		changed(deposit, transactionv1.TransferState_TRANSFER_STATE_COMPLETED),
		malformed,
		changed(pay, transactionv1.TransferState_TRANSFER_STATE_PENDING),
		done, done, // a repeat changes nothing
	)

	in := completedFeedOf(t, base, bob, 1)[0]
	if in.GetKind() != notificationv1.FeedItemKind_FEED_ITEM_KIND_TRANSFER_IN || in.GetCounterpartyAccountId() != alice ||
		in.GetState() != notificationv1.FeedItemState_FEED_ITEM_STATE_COMPLETED || in.GetAmount() != 300 {
		t.Errorf("bob's item = %v, want £3 in from alice", in)
	}
	kinds := map[notificationv1.FeedItemKind]bool{}
	for _, it := range completedFeedOf(t, base, alice, 2) {
		kinds[it.GetKind()] = true
	}
	if !kinds[notificationv1.FeedItemKind_FEED_ITEM_KIND_DEPOSIT] || !kinds[notificationv1.FeedItemKind_FEED_ITEM_KIND_TRANSFER_OUT] {
		t.Errorf("alice's kinds = %v, want her deposit and her payment out", kinds)
	}
	if _, metrics := kittest.Get(t, base+"/metrics"); !strings.Contains(metrics, `kafka_consumer_lag_seconds{group="notification"`) {
		t.Error("/metrics has no kafka_consumer_lag_seconds for the notification group")
	}
	if !strings.Contains(logs.String(), "skipped an event no feed can show") {
		t.Errorf("expected the malformed event to be logged, got:\n%s", logs)
	}
}
