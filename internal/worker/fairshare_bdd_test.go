package worker_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/proto"

	"github.com/complytime-labs/crosscodex/internal/worker"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
)

// fairTask names one task of a job for the fair-share specs.
type fairTask struct{ tenant, job, collection, id string }

// fairTasks returns n tasks of one job, numbered from first.
func fairTasks(tenantID, jobID, collectionID string, first, n int) []fairTask {
	out := make([]fairTask, n)
	for i := range out {
		out[i] = fairTask{tenantID, jobID, collectionID, fmt.Sprintf("%s-%02d", jobID, first+i)}
	}
	return out
}

func fairTaskIDs(tasks ...[]fairTask) []string {
	var ids []string
	for _, ts := range tasks {
		for _, t := range ts {
			ids = append(ids, t.id)
		}
	}
	return ids
}

var _ = Describe("Sharing a worker between jobs (worker.tasks_per_turn)", func() {
	const (
		collectionA = "6f1c0e2a-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
		collectionB = "0d9e8f7a-6b5c-4d3e-9f2a-1b0c9d8e7f6a"
	)

	var (
		bus         *natsbustest.Fake
		llm         *gatedLLM
		tp          *telemetrytest.TestProvider
		logs        *bytes.Buffer
		releaseOnce func()
	)

	BeforeEach(func() {
		bus = &natsbustest.Fake{}
		llm = newGatedLLM()
		logs = &bytes.Buffer{}
		var err error
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		releaseOnce = sync.OnceFunc(func() { close(llm.release) })
		DeferCleanup(func() { releaseOnce() })
	})

	newWorker := func(maxInFlight, tasksPerTurn int, maxQueuedBytes int64) *worker.Worker {
		return worker.New(bus, llm, worker.WorkerConfig{
			MaxAbandonedCollections: 10, MaxInFlight: maxInFlight,
			MaxQueuedBytes: maxQueuedBytes, TasksPerTurn: tasksPerTurn,
			LLM: config.LLMConfig{DefaultModel: "default-model"},
		},
			worker.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
			worker.WithTelemetry(tp.TracerProvider(), tp.MeterProvider()),
			worker.WithAbandonTTL(time.Hour))
	}

	// start starts a worker and stops it at cleanup, releasing the gated
	// completions first so Stop's wait can end.
	start := func(maxInFlight, tasksPerTurn int) *worker.Worker {
		w := newWorker(maxInFlight, tasksPerTurn, 1<<20)
		Expect(w.Start(context.Background())).To(Succeed())
		DeferCleanup(func() {
			releaseOnce()
			Expect(w.Stop(context.Background())).To(Succeed())
		})
		return w
	}

	// message builds the work message of t, as the analysis dispatcher
	// publishes it.
	message := func(t fairTask) *natsbus.Message {
		data, err := proto.Marshal(BuildCompletionPayload("test", "gpt-4", 0.0, 256))
		Expect(err).NotTo(HaveOccurred())
		subject, err := natsbus.WorkSubject(t.tenant, natsbus.TaskRelate, t.job)
		Expect(err).NotTo(HaveOccurred())
		return &natsbus.Message{
			Subject: subject, Data: data,
			Headers: map[string][]string{
				"X-Task-Id": {t.id}, "X-Task-Type": {string(natsbus.TaskRelate)}, "X-Job-Id": {t.job},
				"X-Collection-Id": {t.collection},
			},
			Metadata: natsbus.MessageMetadata{TenantID: t.tenant},
		}
	}

	// deliver hands t to the work subscription on its own goroutine, as the
	// NATS client's delivery goroutine would, and returns a channel closed
	// once the subscription callback returns.
	deliver := func(t fairTask) <-chan struct{} {
		msg := message(t)
		returned := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(returned)
			Expect(bus.Deliver(msg)).To(Succeed())
		}()
		return returned
	}

	// deliverAll delivers tasks in order, each once the previous one is
	// queued, as the NATS client delivers one subscription's messages.
	deliverAll := func(tasks ...[]fairTask) {
		for _, ts := range tasks {
			for _, t := range ts {
				Eventually(deliver(t)).Should(BeClosed())
			}
		}
	}

	// ran lists the task IDs of the results the worker published, in the
	// order it published them.
	ran := func() []string {
		var ids []string
		for _, p := range bus.Published() {
			if strings.HasPrefix(p.Subject, "crosscodex.results.") {
				ids = append(ids, p.Headers["X-Task-Id"][0])
			}
		}
		return ids
	}

	It("starts a later small job's tasks before a large job's backlog drains, never running more than max_in_flight", func() {
		start(1, 2)
		large := fairTasks("tenant-a", "job-a", collectionA, 1, 20)
		small := fairTasks("tenant-a", "job-b", collectionB, 1, 3)

		deliverAll(large[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(large[1:], small)
		releaseOnce()

		Eventually(ran).Should(HaveLen(23))
		// job-a-01 was running when the rest arrived; after it, the jobs take
		// turns of two tasks until job-b has none left.
		Expect(ran()).To(Equal(fairTaskIDs(large[:3], small[:2], large[3:5], small[2:], large[5:])))
		Expect(llm.peak.Load()).To(Equal(int32(1)))
	})

	It("gives each tenant a turn in rotation, however many jobs a tenant has queued", func() {
		start(1, 1)
		a1 := fairTasks("tenant-a", "job-a1", collectionA, 1, 10)
		a2 := fairTasks("tenant-a", "job-a2", collectionA, 1, 10)
		b := fairTasks("tenant-b", "job-b", collectionB, 1, 4)

		deliverAll(a1[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(a1[1:], a2, b)
		releaseOnce()

		Eventually(ran).Should(HaveLen(24))
		// tenant-b gets every other start; tenant-a's turns alternate
		// between its two jobs.
		Expect(ran()[:9]).To(Equal([]string{
			"job-a1-01", "job-a1-02", "job-b-01", "job-a2-01", "job-b-02", "job-a1-03", "job-b-03", "job-a2-02", "job-b-04",
		}))
	})

	It("keeps the in-flight bound while several jobs share the slots", func() {
		start(3, 1)
		a := fairTasks("tenant-a", "job-a", collectionA, 1, 8)
		b := fairTasks("tenant-b", "job-b", collectionB, 1, 8)

		deliverAll(a, b)
		Eventually(llm.running.Load).Should(Equal(int32(3)))
		Consistently(llm.running.Load, 200*time.Millisecond).Should(Equal(int32(3)))
		releaseOnce()

		Eventually(ran).Should(HaveLen(16))
		Expect(llm.peak.Load()).To(Equal(int32(3)))
	})

	It("drops an abandoned job's queued tasks without stalling the job queued behind it", func() {
		start(1, 2)
		large := fairTasks("tenant-a", "job-a", collectionA, 1, 20)
		small := fairTasks("tenant-a", "job-b", collectionB, 1, 3)
		deliverAll(large[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(large[1:], small)

		subject, err := natsbus.AbandonedSubject(natsbus.AbandonedCollection{
			TenantID: "tenant-a", TaskType: natsbus.TaskRelate, JobID: "job-a", CollectionID: collectionA,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(bus.Deliver(&natsbus.Message{Subject: subject, Metadata: natsbus.MessageMetadata{TenantID: "tenant-a"}})).To(Succeed())
		releaseOnce()

		Eventually(func() int64 {
			return counterBy(tp, "worker.tasks.dropped", map[string]string{"reason": "abandoned", "task_type": "relate"})
		}).Should(Equal(int64(19)))
		Eventually(ran).Should(Equal(fairTaskIDs(large[:1], small)), "only the task already running and job-b's tasks publish results")
		Expect(llm.CompleteRequests()).To(HaveLen(4))
	})

	It("stops with nothing queued without dropping anything", func() {
		w := newWorker(1, 8, 1<<20)
		Expect(w.Start(context.Background())).To(Succeed())

		Expect(w.Stop(context.Background())).To(Succeed())

		Expect(counterBy(tp, "worker.tasks.dropped", map[string]string{"reason": "worker_stopping"})).To(BeZero())
		Expect(llm.CompleteRequests()).To(BeEmpty())
	})

	It("drops the queue on Stop and shares the slots afresh after a restart", func() {
		w := newWorker(1, 1, 1<<20)
		Expect(w.Start(context.Background())).To(Succeed())
		before := fairTasks("tenant-a", "job-a", collectionA, 1, 5)
		deliverAll(before[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(before[1:])

		stopped := make(chan error, 1)
		go func() { stopped <- w.Stop(context.Background()) }()
		Consistently(stopped, 100*time.Millisecond).ShouldNot(Receive(), "Stop waits for the running task")
		llm.step <- struct{}{}
		Eventually(stopped).Should(Receive(BeNil()))
		Expect(counterBy(tp, "worker.tasks.dropped", map[string]string{"reason": "worker_stopping", "task_type": "relate"})).To(Equal(int64(4)))

		Expect(w.Start(context.Background())).To(Succeed())
		DeferCleanup(func() {
			releaseOnce()
			Expect(w.Stop(context.Background())).To(Succeed())
		})
		a := fairTasks("tenant-a", "job-a", collectionA, 6, 3)
		b := fairTasks("tenant-b", "job-b", collectionB, 1, 3)
		deliverAll(a[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(a[1:], b)
		releaseOnce()

		Eventually(ran).Should(HaveLen(7))
		Expect(ran()).To(Equal([]string{
			"job-a-01", "job-a-06", "job-a-07", "job-b-01", "job-a-08", "job-b-02", "job-b-03",
		}), "none of the dropped tasks ran; job-a-06 was running when the rest arrived, and the jobs then alternate")
	})

	It("holds the delivery of a task that would overfill the queue until a slot takes one", func() {
		probe := message(fairTask{"tenant-a", "job-a", collectionA, "job-a-01"})
		size := worker.ExportMessageSize(probe)
		w := newWorker(1, 8, 2*size)
		Expect(w.Start(context.Background())).To(Succeed())
		DeferCleanup(func() {
			releaseOnce()
			Expect(w.Stop(context.Background())).To(Succeed())
		})
		tasks := fairTasks("tenant-a", "job-a", collectionA, 1, 4)

		deliverAll(tasks[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(tasks[1:3])
		held := deliver(tasks[3])

		Consistently(held, 200*time.Millisecond).ShouldNot(BeClosed(), "two queued tasks fill max_queued_bytes")
		releaseOnce()
		Eventually(held).Should(BeClosed())
		Eventually(ran).Should(Equal(fairTaskIDs(tasks)))
	})

	It("drops a delivery held for room when the worker stops, and Stop returns once the running task ends", func() {
		probe := message(fairTask{"tenant-a", "job-a", collectionA, "job-a-01"})
		w := newWorker(1, 8, 2*worker.ExportMessageSize(probe))
		Expect(w.Start(context.Background())).To(Succeed())
		DeferCleanup(releaseOnce) // the spec stops the worker itself
		tasks := fairTasks("tenant-a", "job-a", collectionA, 1, 4)

		deliverAll(tasks[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(tasks[1:3])
		held := deliver(tasks[3])
		Consistently(held, 200*time.Millisecond).ShouldNot(BeClosed(), "two queued tasks fill max_queued_bytes")

		stopped := make(chan error, 1)
		go func() { stopped <- w.Stop(context.Background()) }()

		Eventually(held).Should(BeClosed(), "Stop releases the held delivery")
		Consistently(stopped, 200*time.Millisecond).ShouldNot(Receive(), "the running task has not ended")
		releaseOnce()
		Eventually(stopped).Should(Receive(BeNil()))
		Eventually(func() int64 {
			return counterBy(tp, "worker.tasks.dropped", map[string]string{"reason": "worker_stopping", "task_type": "relate"})
		}).Should(Equal(int64(3)), "the held task and the two queued ones")
	})

	It("queues a task larger than max_queued_bytes when the queue is empty", func() {
		w := newWorker(1, 8, 1)
		Expect(w.Start(context.Background())).To(Succeed())
		DeferCleanup(func() {
			releaseOnce()
			Expect(w.Stop(context.Background())).To(Succeed())
		})
		tasks := fairTasks("tenant-a", "job-a", collectionA, 1, 2)

		deliverAll(tasks)
		releaseOnce()

		Eventually(ran).Should(Equal(fairTaskIDs(tasks)))
	})

	It("reports the tasks and bytes waiting for a slot", func() {
		start(1, 8)
		tasks := fairTasks("tenant-a", "job-a", collectionA, 1, 3)
		deliverAll(tasks[:1])
		Eventually(llm.running.Load).Should(Equal(int32(1)))
		deliverAll(tasks[1:])

		gauge := func(name string) int64 {
			m := telemetrytest.FindMetric(tp.GetMetrics(), name)
			Expect(m).NotTo(BeNil())
			v, err := telemetrytest.GaugeValue(m)
			Expect(err).NotTo(HaveOccurred())
			return v
		}
		Expect(gauge("worker.queue.tasks")).To(Equal(int64(2)))
		Expect(gauge("worker.queue.bytes")).To(BeNumerically(">", 0))

		releaseOnce()
		Eventually(ran).Should(HaveLen(3))
		Expect(gauge("worker.queue.tasks")).To(BeZero())
		Expect(gauge("worker.queue.bytes")).To(BeZero())
	})

	DescribeTable("Start refuses a worker that could not queue or share tasks, subscribing to nothing",
		func(maxQueuedBytes int64, tasksPerTurn int, sentinel error, field, advice string) {
			w := newWorker(1, tasksPerTurn, maxQueuedBytes)

			err := w.Start(context.Background())

			Expect(err).To(MatchError(sentinel))
			Expect(err).To(MatchError(ContainSubstring(field)))
			Expect(err).To(MatchError(ContainSubstring(advice)))
			Expect(bus.Subscriptions()).To(BeEmpty())
		},
		Entry("zero max_queued_bytes", int64(0), 8, worker.ErrNoQueueLimit, "worker.max_queued_bytes is 0", "such as the default 67108864"),
		Entry("negative max_queued_bytes", int64(-1), 8, worker.ErrNoQueueLimit, "worker.max_queued_bytes is -1", "such as the default 67108864"),
		Entry("zero tasks_per_turn", int64(1<<20), 0, worker.ErrNoTasksPerTurn, "worker.tasks_per_turn is 0", "such as the default 8"),
		Entry("negative tasks_per_turn", int64(1<<20), -1, worker.ErrNoTasksPerTurn, "worker.tasks_per_turn is -1", "such as the default 8"),
	)
})
