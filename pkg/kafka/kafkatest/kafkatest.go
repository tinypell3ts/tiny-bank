// Package kafkatest gives tests a Kafka of their own, in memory.
package kafkatest

import (
	"testing"

	"github.com/twmb/franz-go/pkg/kfake"
)

// Cluster starts an in-memory Kafka with topics, each of partitions
// partitions, and returns its brokers' addresses. It stops when the test
// ends.
func Cluster(t *testing.T, partitions int32, topics ...string) []string {
	t.Helper()
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(partitions, topics...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	return cluster.ListenAddrs()
}
