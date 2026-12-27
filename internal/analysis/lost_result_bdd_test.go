package analysis_test

import (
	"context"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// deliverAttempt simulates a worker publishing the result of one attempt of
// taskID: the worker echoes the task's X-Retry-Count header, so the collector
// can tell a late answer to an earlier attempt from the current one.
func deliverAttempt(bus *natsbustest.Fake, taskID string, attempt int, result proto.Message, errorMsg string) {
	var data []byte
	if result != nil {
		var err error
		data, err = proto.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
	}
	headers := map[string][]string{
		"X-Task-Id":     {taskID},
		"X-Retry-Count": {strconv.Itoa(attempt)},
	}
	if errorMsg != "" {
		headers["X-Error"] = []string{errorMsg}
	}
	subs := bus.Subscriptions()
	for i := len(subs) - 1; i >= 0; i-- {
		if subs[i].Subject != natsbus.WorkerProgressSubject {
			_ = bus.Deliver(&natsbus.Message{Subject: subs[i].Subject, Data: data, Headers: headers})
			return
		}
	}
}

// retriedByCause sums analysis.tasks.retried by its cause attribute.
func retriedByCause(tp *telemetrytest.TestProvider) map[string]int64 {
	byCause := map[string]int64{}
	m := telemetrytest.FindMetric(tp.GetMetrics(), "analysis.tasks.retried")
	if m == nil {
		return byCause
	}
	sum, ok := m.Data.(metricdata.Sum[int64])
	ExpectWithOffset(1, ok).To(BeTrue())
	for _, dp := range sum.DataPoints {
		v, _ := dp.Attributes.Value(attribute.Key("cause"))
		byCause[v.AsString()] += dp.Value
	}
	return byCause
}

var _ = Describe("Recovering a task whose result is lost", func() {
	var (
		bus       *natsbustest.Fake
		disp      *fakeDispatcher
		observer  *recordingObserver
		tp        *telemetrytest.TestProvider
		collector *analysis.NATSCollector
		ctx       context.Context
		cancel    context.CancelFunc
		ok        *structpb.Struct
	)

	BeforeEach(func() {
		bus = &natsbustest.Fake{}
		disp = &fakeDispatcher{}
		observer = &recordingObserver{}
		var err error
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		collector = analysis.NewNATSCollector(bus, analysis.WithCollectorTelemetry(tp.TracerProvider(), tp.MeterProvider()))
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(func() { cancel() })
		ctx, err = tenant.WithTenant(ctx, "test-tenant")
		Expect(err).NotTo(HaveOccurred())
		ok, err = structpb.NewStruct(map[string]any{"result": "ok"})
		Expect(err).NotTo(HaveOccurred())
	})

	request := func(maxRetries int, ids ...string) analysis.CollectRequest {
		tasks := make([]analyzer.Task, len(ids))
		for i, id := range ids {
			tasks[i] = analyzer.Task{TaskID: id, TaskType: "requires", Payload: &structpb.Struct{}}
		}
		return analysis.CollectRequest{
			TaskType:       natsbus.TaskRequires,
			JobID:          "job-1",
			ExpectedIDs:    ids,
			Tasks:          tasks,
			Timeout:        100 * time.Millisecond,
			StageTimeout:   time.Hour,
			SuccessTimeout: time.Hour,
			MaxRetries:     maxRetries,
			Backoff:        time.Millisecond,
			Dispatcher:     disp,
			Progress:       observer,
		}
	}

	type outcome struct {
		results []analyzer.TaskResult
		err     error
	}
	await := func(handle *analysis.CollectionHandle) chan outcome {
		done := make(chan outcome, 1)
		go func() {
			r, err := collector.AwaitResults(ctx, handle)
			done <- outcome{r, err}
		}()
		return done
	}

	It("re-sends a task with no result once the pool is silent for Timeout, and completes when it answers", func() {
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1", "t-2"))
		Expect(err).NotTo(HaveOccurred())
		deliverAttempt(bus, "t-1", 0, ok, "") // t-2's result is lost
		done := await(handle)

		Eventually(disp.recordedRedispatches, time.Second).Should(HaveLen(1))
		Expect(disp.recordedRedispatches()[0]).To(Equal(redispatchCall{taskID: "t-2", collectionID: handle.CollectionID, retryCount: 1}))
		deliverAttempt(bus, "t-2", 1, ok, "")

		var got outcome
		Eventually(done, time.Second).Should(Receive(&got))
		Expect(got.err).NotTo(HaveOccurred())
		Expect(got.results).To(HaveLen(2))
		Expect(disp.recordedRedispatches()).To(HaveLen(1), "exactly one re-send")
		Expect(observer.snapshot()).To(Equal(observedProgress{succeeded: 2, retried: 1, results: 2}))
		Expect(retriedByCause(tp)).To(Equal(map[string]int64{"lost_result": 1}))
		Expect(abandonsOn(bus)).To(Equal([]natsbus.AbandonedCollection{{
			TenantID: "test-tenant", TaskType: natsbus.TaskRequires, JobID: "job-1", CollectionID: handle.CollectionID,
		}}), "a completed collection that re-sent tasks abandons the copies still queued")
	})

	It("fails with the idle-timeout error once a task with no result has used its retry budget", func() {
		handle, err := collector.PrepareCollect(ctx, request(2, "t-1", "t-2"))
		Expect(err).NotTo(HaveOccurred())
		deliverAttempt(bus, "t-1", 0, ok, "") // every result of t-2 is lost

		results, err := collector.AwaitResults(ctx, handle)

		Expect(err).To(MatchError(analysis.ErrTaskTimeout))
		Expect(err.Error()).To(ContainSubstring("no task result or worker progress for 100ms, 1 of 2 tasks complete"))
		Expect(err.Error()).To(ContainSubstring("a task still unanswered has used all analysis.engine.max_retries (2) re-sends"))
		Expect(err.Error()).To(ContainSubstring("check that LLM workers are running"))
		Expect(results).To(HaveLen(1))
		Expect(disp.recordedRedispatches()).To(Equal([]redispatchCall{
			{taskID: "t-2", collectionID: handle.CollectionID, retryCount: 1},
			{taskID: "t-2", collectionID: handle.CollectionID, retryCount: 2},
		}))
		Expect(observer.snapshot().retried).To(Equal(2))
	})

	It("keeps the idle-timeout error unchanged and re-sends nothing when max_retries is 0", func() {
		handle, err := collector.PrepareCollect(ctx, request(0, "t-1"))
		Expect(err).NotTo(HaveOccurred())

		_, err = collector.AwaitResults(ctx, handle)

		Expect(err).To(MatchError(analysis.ErrTaskTimeout))
		Expect(err.Error()).To(ContainSubstring("0 of 1 tasks complete; check that LLM workers are running"))
		Expect(disp.recordedRedispatches()).To(BeEmpty())
	})

	It("counts a task once when its original result arrives late after the re-send", func() {
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1", "t-2"))
		Expect(err).NotTo(HaveOccurred())
		done := await(handle)

		Eventually(disp.recordedRedispatches, time.Second).Should(HaveLen(2))
		deliverAttempt(bus, "t-1", 0, ok, "") // the original, late
		deliverAttempt(bus, "t-1", 1, ok, "") // the re-sent copy's answer
		deliverAttempt(bus, "t-2", 1, ok, "")

		var got outcome
		Eventually(done, time.Second).Should(Receive(&got))
		Expect(got.err).NotTo(HaveOccurred())
		Expect(got.results).To(HaveLen(2))
		Expect(observer.snapshot()).To(Equal(observedProgress{succeeded: 2, retried: 2, results: 3}))
	})

	It("recovers a task whose error result was lost, and ignores that error when it arrives late", func() {
		// As on the live stack: attempt 0 failed with audit_failed and its
		// error result was lost.
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1"))
		Expect(err).NotTo(HaveOccurred())
		done := await(handle)

		Eventually(disp.recordedRedispatches, time.Second).Should(HaveLen(1))
		deliverAttempt(bus, "t-1", 0, nil, natsbus.ResultErrorAuditFailed)
		deliverAttempt(bus, "t-1", 1, ok, "")

		var got outcome
		Eventually(done, time.Second).Should(Receive(&got))
		Expect(got.err).NotTo(HaveOccurred())
		Expect(got.results).To(HaveLen(1))
		Expect(got.results[0].Error).NotTo(HaveOccurred())
		Expect(observer.snapshot()).To(Equal(observedProgress{succeeded: 1, retried: 1, results: 2}))
	})

	It("re-sends nothing and fails once any pending task has used its budget, even if another has budget left", func() {
		// t-1 spent its one retry on a worker error; t-2 never retried.
		handle, err := collector.PrepareCollect(ctx, request(1, "t-1", "t-2"))
		Expect(err).NotTo(HaveOccurred())
		deliverAttempt(bus, "t-1", 0, nil, natsbus.ResultErrorRateLimited)

		var got outcome
		Eventually(await(handle), 2*time.Second).Should(Receive(&got), "a re-send of t-2 would keep the collection waiting")
		results, err := got.results, got.err

		Expect(err).To(MatchError(analysis.ErrTaskTimeout))
		Expect(err.Error()).To(ContainSubstring("a task still unanswered has used all analysis.engine.max_retries (1) re-sends"))
		Expect(results).To(BeEmpty())
		Expect(disp.recordedRedispatches()).To(Equal([]redispatchCall{
			{taskID: "t-1", collectionID: handle.CollectionID, retryCount: 1},
		}), "only the worker-error retry; t-2 is not re-sent")
		Expect(observer.snapshot().retried).To(Equal(1))
		Expect(retriedByCause(tp)).To(Equal(map[string]int64{"rate_limit": 1}))
	})

	It("re-sends nothing and fails with the plain idle-timeout error when a pending task has no original task", func() {
		req := request(3, "t-1", "t-2")
		req.Tasks = req.Tasks[:1] // t-2 is expected but cannot be re-sent
		handle, err := collector.PrepareCollect(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		var got outcome
		Eventually(await(handle), 2*time.Second).Should(Receive(&got), "a re-send would keep the collection waiting")
		err = got.err

		Expect(err).To(MatchError(analysis.ErrTaskTimeout))
		Expect(err.Error()).NotTo(ContainSubstring("has used all"))
		Expect(disp.recordedRedispatches()).To(BeEmpty(), "t-1 is not re-sent either")
		Expect(observer.snapshot().retried).To(Equal(0))
	})

	It("re-sends nothing and keeps waiting when every result arrived as the idle timer fired", func() {
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1"))
		Expect(err).NotTo(HaveOccurred())
		deliverAttempt(bus, "t-1", 0, ok, "")

		resent, exhausted := collector.ExportResendLost(ctx, handle)

		Expect(resent).To(BeTrue())
		Expect(exhausted).To(BeFalse())
		Expect(disp.recordedRedispatches()).To(BeEmpty())
		Expect(observer.snapshot().retried).To(Equal(0))
		Expect(retriedByCause(tp)).To(BeEmpty())
	})

	It("fails a re-sent task normally when its current attempt reports a non-retryable error", func() {
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1"))
		Expect(err).NotTo(HaveOccurred())
		done := await(handle)

		Eventually(disp.recordedRedispatches, time.Second).Should(HaveLen(1))
		deliverAttempt(bus, "t-1", 1, nil, natsbus.ResultErrorAuditFailed)

		var got outcome
		Eventually(done, time.Second).Should(Receive(&got))
		Expect(got.err).NotTo(HaveOccurred())
		Expect(got.results).To(HaveLen(1))
		Expect(got.results[0].Error).To(MatchError(llmclient.ErrAuditFailed))
		Expect(disp.recordedRedispatches()).To(HaveLen(1))
		Expect(observer.snapshot()).To(Equal(observedProgress{
			failures: map[analysis.FailureKey]int{{Reason: analysis.FailureAuditFailed}: 1}, retried: 1, results: 1}))
	})

	It("re-sends nothing when the job is cancelled while it waits", func() {
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1"))
		Expect(err).NotTo(HaveOccurred())
		done := await(handle)
		cancel()

		var got outcome
		Eventually(done, time.Second).Should(Receive(&got))
		Expect(got.err).To(MatchError(context.Canceled))
		Consistently(disp.recordedRedispatches, 3*handle.Req.Timeout).Should(BeEmpty())
	})

	It("re-sends nothing while worker progress ticks show the pool busy", func() {
		req := request(3, "t-1")
		req.StageTimeout = 500 * time.Millisecond
		handle, err := collector.PrepareCollect(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		stopTicks := make(chan struct{})
		ticksStopped := make(chan struct{})
		DeferCleanup(func() { close(stopTicks); <-ticksStopped })
		go func() {
			defer GinkgoRecover()
			defer close(ticksStopped)
			for {
				select {
				case <-stopTicks:
					return
				case <-time.After(20 * time.Millisecond):
					deliverTick(bus)
				}
			}
		}()

		_, err = collector.AwaitResults(ctx, handle)

		Expect(err).To(MatchError(analysis.ErrStageTimeout))
		Expect(disp.recordedRedispatches()).To(BeEmpty())
	})

	It("keeps a task's late answer, and adds no failure, when its re-send then cannot be published", func() {
		answered := make(chan struct{})
		disp.redispatchFn = func(context.Context, analyzer.Task, natsbus.TaskType, string, int) error {
			deliverAttempt(bus, "t-1", 0, ok, "") // the original arrives while the re-send is going out
			close(answered)
			return natsbus.ErrPublishFailed
		}
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1"))
		Expect(err).NotTo(HaveOccurred())

		results, err := collector.AwaitResults(ctx, handle)

		Expect(answered).To(BeClosed())
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(1))
		Expect(results[0].Error).NotTo(HaveOccurred())
		Expect(observer.snapshot()).To(Equal(observedProgress{succeeded: 1, retried: 1, results: 1}))
	})

	It("fails the task when its re-send cannot be published", func() {
		disp.redispatchFn = func(context.Context, analyzer.Task, natsbus.TaskType, string, int) error {
			return natsbus.ErrPublishFailed
		}
		handle, err := collector.PrepareCollect(ctx, request(3, "t-1"))
		Expect(err).NotTo(HaveOccurred())

		results, err := collector.AwaitResults(ctx, handle)

		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(1))
		Expect(results[0].Error).To(MatchError(analysis.ErrRetryExhausted))
		Expect(results[0].Error).To(MatchError(natsbus.ErrPublishFailed))
		Expect(observer.snapshot()).To(Equal(observedProgress{
			failures: map[analysis.FailureKey]int{{Reason: analysis.FailureRedispatchFailed}: 1}, retried: 1}))
	})
})
