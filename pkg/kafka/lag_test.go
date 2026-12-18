package kafka

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/tinypell3ts/tiny-bank/pkg/kafka/kafkatest"
)

// lags returns kafka_consumer_lag_seconds from reg, by partition.
func lags(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "partition" {
					got[l.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	return got
}

// TestLagIsTheAgeOfAStuckMessage: while a message can't be handled, its
// partition's lag is its age, and grows, though nothing new is fetched. The
// other partition has none. Once it's handled, the lag is 0, and once
// Consume stops, there's no series left to read as "all is well".
func TestLagIsTheAgeOfAStuckMessage(t *testing.T) {
	brokers := kafkatest.Cluster(t, 2, "transfers")
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	hourOld := &kgo.Record{Topic: "transfers", Partition: 1, Value: []byte("stuck"), Timestamp: time.Now().Add(-time.Hour)}
	if err := client.ProduceSync(t.Context(), hourOld).FirstErr(); err != nil {
		t.Fatal(err)
	}

	var fixed atomic.Bool
	reg := prometheus.NewRegistry()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() {
		done <- Consume(ctx, brokers, "lag", []string{"transfers"}, func(context.Context, Message) error {
			if !fixed.Load() {
				return errors.New("database down")
			}
			return nil
		}, discard, reg)
	}()

	hour := time.Hour.Seconds()
	eventually(t, "the stuck message's age", func() bool { return lags(t, reg)["1"] >= hour })
	first := lags(t, reg)
	if idle, ok := first["0"]; !ok || idle != 0 || first["1"] > hour+60 {
		t.Errorf("lags = %v, want 0 for partition 0 and about an hour for partition 1", first)
	}
	eventually(t, "the lag growing", func() bool { return lags(t, reg)["1"] > first["1"] })

	fixed.Store(true)
	eventually(t, "no lag once it's handled", func() bool {
		lag, ok := lags(t, reg)["1"]
		return ok && lag == 0
	})
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if left := lags(t, reg); len(left) != 0 {
		t.Errorf("lags after Consume stopped = %v, want none", left)
	}
}

// TestLagGrowsWhileAPartitionCantBeRead: a partition whose fetches fail has
// no message in hand, but it isn't up to date either. Its lag grows until a
// message gets through, and the partition that can be read keeps none.
func TestLagGrowsWhileAPartitionCantBeRead(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(2, "transfers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	var broken atomic.Bool
	broken.Store(true)
	// Kafka answers everything but a fetch of partition 1, which has lost
	// its leader: an error franz-go would retry without telling us.
	cluster.ControlKey(kmsg.Fetch.Int16(), func(r kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		req := r.(*kmsg.FetchRequest)
		resp := req.ResponseKind().(*kmsg.FetchResponse)
		for _, topic := range req.Topics {
			for _, p := range topic.Partitions {
				if p.Partition != 1 {
					continue
				}
				failed := kmsg.NewFetchResponseTopicPartition()
				failed.Partition, failed.ErrorCode = 1, kerr.NotLeaderForPartition.Code
				rt := kmsg.NewFetchResponseTopic()
				rt.Topic, rt.TopicID = topic.Topic, topic.TopicID
				rt.Partitions = append(rt.Partitions, failed)
				resp.Topics = append(resp.Topics, rt)
			}
		}
		return resp, nil, broken.Load() && len(resp.Topics) > 0
	})

	reg := prometheus.NewRegistry()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Consume(ctx, cluster.ListenAddrs(), "unreadable", []string{"transfers"},
			func(context.Context, Message) error { return nil }, discard, reg)
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	// Longer than one retry, so it counts from the first error, not the last.
	eventually(t, "the lag growing", func() bool { return lags(t, reg)["1"] > 2*retryPause.Seconds() })
	if readable, ok := lags(t, reg)["0"]; !ok || readable != 0 {
		t.Errorf("the readable partition's lag = %v, %v; want 0", readable, ok)
	}

	broken.Store(false)
	client, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.ProduceSync(t.Context(), &kgo.Record{Topic: "transfers", Partition: 1, Value: []byte("through")}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no lag once it can be read", func() bool {
		lag, ok := lags(t, reg)["1"]
		return ok && lag == 0
	})
}

// TestAFetchFailureEndsWhenItsErrorsDo: nothing says a quiet partition can
// be read again, so its failure expires, except when franz-go has stopped
// fetching it for good.
func TestAFetchFailureEndsWhenItsErrorsDo(t *testing.T) {
	tp := topicPartition{"transfers", 0}
	start := time.Now()
	for name, tc := range map[string]struct {
		err  error
		want time.Duration // the lag a minute after the last error
	}{
		"a passing error":          {kerr.NotLeaderForPartition, 0},
		"one franz-go gives up on": {&kgo.ErrDecompressTooLarge{}, 70 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			w := &worker{}
			c := &consumer{workers: map[topicPartition]*worker{tp: w}}
			c.fetchFailed(tp, tc.err, start)
			c.fetchFailed(tp, tc.err, start.Add(10*time.Second))
			if got := w.lag(start.Add(15 * time.Second)); got != 15*time.Second {
				t.Errorf("lag while it fails = %v, want 15s, since the first error", got)
			}
			if got := w.lag(start.Add(70 * time.Second)); got != tc.want {
				t.Errorf("lag a minute after the last error = %v, want %v", got, tc.want)
			}
		})
	}
}
