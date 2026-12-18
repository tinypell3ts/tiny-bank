package kafka

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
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
		"How long ago the message being handled was sent, or 0 if none is waiting, for each partition this pod has.",
		[]string{"topic", "partition"}, prometheus.Labels{"group": group})}
}

func (l lagCollector) Describe(descs chan<- *prometheus.Desc) { descs <- l.desc }

func (l lagCollector) Collect(metrics chan<- prometheus.Metric) {
	l.consumer.mu.Lock()
	defer l.consumer.mu.Unlock()
	for tp, w := range l.consumer.workers {
		metrics <- prometheus.MustNewConstMetric(l.desc, prometheus.GaugeValue, w.lag().Seconds(),
			tp.topic, strconv.Itoa(int(tp.partition)))
	}
}

// lag is how long ago the message w is handling was sent, or 0 if it has
// none. Never negative: the sender's clock may be a little ahead.
func (w *worker) lag() time.Duration {
	sent := w.handling.Load()
	if sent == nil {
		return 0
	}
	return max(0, time.Since(*sent))
}
