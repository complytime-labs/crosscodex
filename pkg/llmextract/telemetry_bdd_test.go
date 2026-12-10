//go:build !integration

package llmextract_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"

	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("Extractor telemetry", func() {
	var (
		tp  *telemetrytest.TestProvider
		llm *llmclienttest.Fake
		ext *llmextract.Extractor
		ctx context.Context
	)

	BeforeEach(func() {
		var err error
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		llm = &llmclienttest.Fake{}
		ext, err = llmextract.New(llm, newRegistry(), llmextract.WithTelemetry(tp.TracerProvider(), tp.MeterProvider()))
		Expect(err).NotTo(HaveOccurred())
		ctx, err = tenant.WithTenant(context.Background(), "tenant-a")
		Expect(err).NotTo(HaveOccurred())
	})

	counted := func(name string) int64 {
		m := telemetrytest.FindMetric(tp.GetMetrics(), name)
		Expect(m).NotTo(BeNil(), name)
		v, err := telemetrytest.CounterValue(m)
		Expect(err).NotTo(HaveOccurred())
		return v
	}

	It("records a span with the tenant, operation and counts, and the call metrics, without document text", func() {
		answered := 0
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			answered++
			if answered == 1 {
				return reply("garbage"), nil
			}
			return reply(`[{"elements":["e1","e2"]}]`), nil
		}
		opts := testOptions()
		opts.Concurrency = 1

		_, err := ext.Extract(ctx, docElements(1), opts)
		Expect(err).NotTo(HaveOccurred())

		span := telemetrytest.FindSpan(tp.GetSpans(), "llmextract.Extract")
		Expect(span).NotTo(BeNil())
		for key, want := range map[string]attribute.Value{
			"tenant.id": attribute.StringValue("tenant-a"), "operation": attribute.StringValue("llm_extraction.extract"),
			"llm_extraction.chunks": attribute.IntValue(1), "llm_extraction.calls": attribute.IntValue(2),
			"llm_extraction.controls": attribute.IntValue(1),
		} {
			got, ok := telemetrytest.SpanAttribute(span, key)
			Expect(ok).To(BeTrue(), key)
			Expect(got).To(Equal(want), key)
		}
		for _, kv := range span.Attributes() {
			Expect(kv.Value.String()).NotTo(ContainSubstring("Heading"))
		}
		Expect(counted("crosscodex.catalog.llm_extraction.calls.total")).To(Equal(int64(2)))
		Expect(counted("crosscodex.catalog.llm_extraction.inflight")).To(BeZero())
		count, err := telemetrytest.HistogramCount(telemetrytest.FindMetric(tp.GetMetrics(), "crosscodex.catalog.llm_extraction.call.duration_ms"))
		Expect(err).NotTo(HaveOccurred())
		Expect(count).To(Equal(uint64(2)))
	})

	It("marks the span failed and counts an LLM error", func() {
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return nil, fmt.Errorf("down: %w", llmclient.ErrGatewayUnavailable)
		}

		_, err := ext.Extract(ctx, docElements(1), testOptions())
		Expect(err).To(HaveOccurred())

		span := telemetrytest.FindSpan(tp.GetSpans(), "llmextract.Extract")
		Expect(span.Status().Description).To(ContainSubstring("down"))
		Expect(counted("crosscodex.catalog.llm_extraction.calls.total")).To(Equal(int64(1)))
		Expect(counted("crosscodex.catalog.llm_extraction.inflight")).To(BeZero())
	})

	It("counts a call re-sent after a timeout, and the timed-out call as an error", func() {
		answered := 0
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			answered++
			if answered == 1 {
				return nil, fmt.Errorf("slow: %w", llmclient.ErrTimeout)
			}
			return reply(`[{"elements":["e1","e2"]}]`), nil
		}
		opts := testOptions()
		opts.TimeoutRetries = 1

		_, err := ext.Extract(ctx, docElements(1), opts)
		Expect(err).NotTo(HaveOccurred())

		span := telemetrytest.FindSpan(tp.GetSpans(), "llmextract.Extract")
		got, ok := telemetrytest.SpanAttribute(span, "llm_extraction.timeout_retries")
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal(attribute.IntValue(1)))
		Expect(counted("crosscodex.catalog.llm_extraction.timeout_retries.total")).To(Equal(int64(1)))
		Expect(counted("crosscodex.catalog.llm_extraction.calls.total")).To(Equal(int64(2)))
	})
})
