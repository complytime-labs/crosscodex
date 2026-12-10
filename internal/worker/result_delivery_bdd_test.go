package worker_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"

	"github.com/complytime-labs/crosscodex/internal/worker"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
)

var _ = Describe("Handler result delivery", func() {
	var (
		logs *bytes.Buffer
		bus  *natsbustest.Fake
		llm  *llmclienttest.Fake
		tp   *telemetrytest.TestProvider
		w    *worker.Worker
	)

	const resultSubject = "crosscodex.results.tenant-a.requires.job-1"
	tick := natsbustest.Publication{Subject: natsbus.WorkerProgressSubject}

	BeforeEach(func() {
		logs = &bytes.Buffer{}
		bus = &natsbustest.Fake{}
		llm = newStubLLM()
		var err error
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		w = worker.New(bus, llm, worker.WorkerConfig{MaxAbandonedCollections: 10, MaxInFlight: 1, MaxQueuedBytes: 1 << 20, TasksPerTurn: 8, LLM: config.LLMConfig{DefaultModel: "default-model"}},
			worker.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
			worker.WithTelemetry(tp.TracerProvider(), tp.MeterProvider()), worker.WithAbandonTTL(time.Hour))
	})

	// requiresTask is attempt 2 of a requires task, as a collector re-sends it.
	requiresTask := func() *natsbus.Message {
		data, err := proto.Marshal(BuildCompletionPayload("test", "gpt-4", 0.0, 256))
		Expect(err).NotTo(HaveOccurred())
		return &natsbus.Message{
			Subject: "crosscodex.work.tenant-a.requires.job-1",
			Data:    data,
			Headers: map[string][]string{
				"X-Task-Id":     {"task-1"},
				"X-Task-Type":   {string(natsbus.TaskRequires)},
				"X-Job-Id":      {"job-1"},
				"X-Retry-Count": {"2"},
			},
			Metadata: natsbus.MessageMetadata{TenantID: "tenant-a"},
		}
	}

	publishErrors := func() int64 {
		m := telemetrytest.FindMetric(tp.GetMetrics(), "worker.errors")
		if m == nil {
			return 0
		}
		var n int64
		for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
			if v, ok := dp.Attributes.Value("error_category"); ok && v.AsString() == "publish_error" {
				n += dp.Value
			}
		}
		return n
	}

	DescribeTable("publishes the result confirmed, echoing the attempt it answers",
		func(llmErr error, wantError []string) {
			if llmErr != nil {
				llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
					return nil, llmErr
				}
			}
			Expect(worker.ExportHandleMessage(w, context.Background(), requiresTask())).To(Succeed())

			published := bus.Published()
			Expect(published).To(HaveLen(2))
			Expect(published[0].Subject).To(Equal(resultSubject))
			Expect(published[0].Confirmed).To(BeTrue())
			Expect(published[0].Headers).To(HaveKeyWithValue("X-Retry-Count", []string{"2"}))
			Expect(published[0].Headers["X-Error"]).To(Equal(wantError))
			Expect(published[1]).To(Equal(tick))
		},
		Entry("a success", nil, nil),
		Entry("an error", errors.New("gateway down"), []string{"llm_error"}),
		Entry("an unaudited call", fmt.Errorf("audit: %w", llmclient.ErrAuditFailed), []string{natsbus.ResultErrorAuditFailed}),
	)

	It("publishes the result once more when the server does not confirm the first, then ticks", func() {
		var calls atomic.Int32
		bus.PublishConfirmedFunc = func(context.Context, string, []byte, map[string][]string) error {
			if calls.Add(1) == 1 {
				return fmt.Errorf("publish: %w", natsbus.ErrNotConfirmed)
			}
			return nil
		}

		Expect(worker.ExportHandleMessage(w, context.Background(), requiresTask())).To(Succeed())

		published := bus.Published()
		Expect(published).To(HaveLen(3))
		Expect(published[0]).To(Equal(published[1]), "the same result, published twice")
		Expect(published[2]).To(Equal(tick))
		Expect(logs.String()).To(ContainSubstring("did not confirm a task result; publishing it again"))
		Expect(publishErrors()).To(BeZero())
	})

	It("gives up after the second unconfirmed publish, without a tick, and says the stage re-sends the task", func() {
		bus.PublishConfirmedFunc = func(context.Context, string, []byte, map[string][]string) error {
			return fmt.Errorf("publish: %w", natsbus.ErrNotConfirmed)
		}

		Expect(worker.ExportHandleMessage(w, context.Background(), requiresTask())).To(Succeed())

		published := bus.Published()
		Expect(published).To(HaveLen(2))
		Expect(published[1].Subject).To(Equal(resultSubject))
		Expect(logs.String()).To(ContainSubstring("failed to publish result"))
		Expect(logs.String()).To(ContainSubstring("analysis.engine.task_timeout"))
		Expect(publishErrors()).To(Equal(int64(1)))
	})

	It("gives up on an error result after the second unconfirmed publish, without a tick", func() {
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return nil, errors.New("gateway down")
		}
		bus.PublishConfirmedFunc = func(context.Context, string, []byte, map[string][]string) error {
			return fmt.Errorf("publish: %w", natsbus.ErrNotConfirmed)
		}

		Expect(worker.ExportHandleMessage(w, context.Background(), requiresTask())).To(Succeed())

		published := bus.Published()
		Expect(published).To(HaveLen(2))
		Expect(published[0]).To(Equal(published[1]), "the same error result, published twice")
		Expect(published[1].Subject).To(Equal(resultSubject))
		Expect(published[1].Headers["X-Error"]).To(Equal([]string{"llm_error"}))
		Expect(logs.String()).To(ContainSubstring("failed to publish error result"))
		Expect(publishErrors()).To(Equal(int64(1)))
	})

	DescribeTable("does not publish again when the publish failed outright",
		func(err error) {
			bus.PublishConfirmedFunc = func(context.Context, string, []byte, map[string][]string) error { return err }

			Expect(worker.ExportHandleMessage(w, context.Background(), requiresTask())).To(Succeed())

			Expect(bus.Published()).To(HaveLen(1))
			Expect(strings.Count(logs.String(), "publishing it again")).To(BeZero())
			Expect(publishErrors()).To(Equal(int64(1)))
		},
		Entry("a failed publish", natsbus.ErrPublishFailed),
		Entry("a publish ack timeout that is not positive, which sent nothing", fmt.Errorf("%w: %w", natsbus.ErrPublishFailed, natsbus.ErrNotConfirmed)),
	)
})
