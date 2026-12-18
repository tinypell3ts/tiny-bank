package kafka

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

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
