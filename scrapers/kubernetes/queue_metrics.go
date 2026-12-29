package kubernetes

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	queueLabels = []string{"scraper_id"}

	queueEnqueued = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "shared_informer_enqueued_total",
		Help: "The total number of enqueued items",
	}, queueLabels)
	queueDequeued = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "shared_informer_dequeued_total",
		Help: "The total number of dequeued items",
	}, queueLabels)
	queueDeduped = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "shared_informer_deduped_total",
		Help: "The total number of deduped items",
	}, queueLabels)
	queueSize = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "shared_informer_size",
		Help: "The current size of the queue",
	}, queueLabels)
	queueDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "shared_informer_duration",
		Help:    "Time an object spent in the queue in milliseconds",
		Buckets: []float64{1, 10, 50, 100, 500, 1_000, 3_000, 10_000, 30_000, 60_000, 300_000},
	}, queueLabels)
)

// queueMetrics reports the events of one scraper's queue to Prometheus.
type queueMetrics struct {
	scraperID string
}

func (m queueMetrics) Enqueue(_ *QueueItem, size int) {
	queueEnqueued.WithLabelValues(m.scraperID).Inc()
	m.SetSize(size)
}

func (m queueMetrics) Dequeue(_ *QueueItem, queued time.Duration, size int) {
	queueDequeued.WithLabelValues(m.scraperID).Inc()
	queueDuration.WithLabelValues(m.scraperID).Observe(float64(queued.Milliseconds()))
	m.SetSize(size)
}

func (m queueMetrics) Dedupe(_ *QueueItem, size int) {
	queueDeduped.WithLabelValues(m.scraperID).Inc()
	m.SetSize(size)
}

func (m queueMetrics) SetSize(size int) {
	queueSize.WithLabelValues(m.scraperID).Set(float64(size))
}
