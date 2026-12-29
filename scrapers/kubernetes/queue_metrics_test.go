package kubernetes

import (
	"time"

	"github.com/flanksource/commons/collections"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

var _ = Describe("Queue metrics", func() {
	It("counts each scraper's items apart", func() {
		queues := map[string]*collections.Queue[*QueueItem]{}
		for _, scraperID := range []string{"metrics-a", "metrics-b"} {
			queue, err := collections.NewQueue(collections.QueueOpts[*QueueItem]{
				Metrics:    queueMetrics{scraperID: scraperID},
				Comparator: pqComparator,
				Equals:     queueItemIsEqual,
				Dedupe:     true,
			})
			Expect(err).ToNot(HaveOccurred())
			queues[scraperID] = queue
		}

		for _, name := range []string{"one", "two"} {
			queues["metrics-a"].Enqueue(&QueueItem{Operation: QueueItemOperationAdd, Obj: getUnstructured("Pod", name, time.Now())})
		}
		queues["metrics-b"].Enqueue(&QueueItem{Operation: QueueItemOperationAdd, Obj: getUnstructured("Pod", "three", time.Now())})
		_, ok := queues["metrics-a"].Dequeue()
		Expect(ok).To(BeTrue())

		Expect(testutil.ToFloat64(queueEnqueued.WithLabelValues("metrics-a"))).To(Equal(2.0))
		Expect(testutil.ToFloat64(queueDequeued.WithLabelValues("metrics-a"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(queueSize.WithLabelValues("metrics-a"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(queueSize.WithLabelValues("metrics-b"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(queueDequeued.WithLabelValues("metrics-b"))).To(BeZero())
	})
})
