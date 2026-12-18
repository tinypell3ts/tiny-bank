package kafka

import (
	"errors"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
)

// lagCollector reports how far behind a consumer is, for each partition it
// has now. It works the lag out as it's scraped, rather than keeping a
// gauge up to date, so a stuck partition's lag keeps growing while nothing
// else happens, and a partition that moves away takes its series with it.
//
// Lag is a time, not a count of messages. A count needs the partition's
// newest offset, which a member stops hearing while the partition is paused
// behind a stuck message, just when it matters.
type lagCollector struct {
	consumer *consumer
	desc     *prometheus.Desc
}

func newLagCollector(c *consumer, group string) lagCollector {
	return lagCollector{consumer: c, desc: prometheus.NewDesc("kafka_consumer_lag_seconds",
		"How long ago the message being handled was sent, or how long the partition has failed to be read, or 0 if neither, for each partition this pod has.",
		[]string{"topic", "partition"}, prometheus.Labels{"group": group})}
}

func (l lagCollector) Describe(descs chan<- *prometheus.Desc) { descs <- l.desc }

func (l lagCollector) Collect(metrics chan<- prometheus.Metric) {
	l.consumer.mu.Lock()
	defer l.consumer.mu.Unlock()
	now := time.Now()
	for tp, w := range l.consumer.workers {
		metrics <- prometheus.MustNewConstMetric(l.desc, prometheus.GaugeValue, w.lag(now).Seconds(),
			tp.topic, strconv.Itoa(int(tp.partition)))
	}
}

// lag is how long ago the message w is handling was sent, or how long its
// partition has failed to be read, whichever is longer; 0 if neither. Never
// negative: the sender's clock may be a little ahead.
func (w *worker) lag(now time.Time) time.Duration {
	lag := w.failure.age(now)
	if sent := w.handling.Load(); sent != nil {
		lag = max(lag, now.Sub(*sent))
	}
	return lag
}

// fetchFailure is a partition that can't be read: from its first error to
// its latest. The zero value is one that can.
type fetchFailure struct {
	first, latest time.Time
	stopped       bool // franz-go has given up on the partition
}

// failureExpires is how long after its latest error a partition counts as
// readable again. An error that persists comes back about every retryPause,
// but franz-go doesn't report a fetch that worked and found nothing, so on
// a quiet partition the errors stopping is the only sign of recovery.
const failureExpires = 30 * time.Second

func (f fetchFailure) age(now time.Time) time.Duration {
	if f.first.IsZero() || (!f.stopped && now.Sub(f.latest) > failureExpires) {
		return 0
	}
	return now.Sub(f.first)
}

// fetchFailed records that fetching tp failed with err at now, so its lag
// grows until it can be read again.
func (c *consumer) fetchFailed(tp topicPartition, err error, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.workers[tp]
	if !ok {
		return // moved away, or an error that isn't about one partition
	}
	if w.failure.age(now) == 0 {
		w.failure = fetchFailure{first: now}
	}
	w.failure.latest = now
	// franz-go reports this one once, then never fetches the partition again.
	if _, tooLarge := errors.AsType[*kgo.ErrDecompressTooLarge](err); tooLarge {
		w.failure.stopped = true
	}
}
