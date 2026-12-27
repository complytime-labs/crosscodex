package analysis_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/internal/testspecs"
	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/analyzer/analyzertest"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

func TestAnalysisBDD(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Analysis Engine BDD Suite")
}

var restoreLogs func()

var _ = BeforeSuite(func() {
	restoreLogs = testspecs.RedirectLogsToGinkgo()
})

var _ = AfterSuite(func() {
	restoreLogs()
})

// --- Engine test fakes ---

// newStubOf returns an analyzertest.Stub whose unscripted behavior suits engine
// specs: GenerateWork yields no tasks and Aggregate yields a bare Output
// naming the analyzer. Metadata is an empty map rather than nil to match the
// Output shape the pre-migration stubs returned (engine.go also tolerates nil
// and creates the map when flagging partial results, so this is
// shape-preservation, not a requirement). Specs override GenerateWorkFunc /
// AggregateFunc.
func newStubOf[T proto.Message](name string, schema proto.Message, deps ...string) *analyzertest.Stub[T] {
	return &analyzertest.Stub[T]{
		AnalyzerName: name,
		Dependencies: deps,
		Schema:       schema,
		GenerateWorkFunc: func(context.Context, T, analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
			return nil, nil
		},
		AggregateFunc: func(context.Context, []analyzer.TaskResult) (*analyzer.Output, error) {
			return &analyzer.Output{AnalyzerName: name, Metadata: map[string]string{}}, nil
		},
	}
}

// newStub creates an analyzer.Analyzer[*emptypb.Empty] with the given name and
// dependencies.
func newStub(name string, deps ...string) *analyzertest.Stub[*emptypb.Empty] {
	return newStubOf[*emptypb.Empty](name, &emptypb.Empty{}, deps...)
}

// newStubWithTasks creates a stub analyzer that generates the specified tasks.
func newStubWithTasks(name string, tasks []analyzer.Task, deps ...string) *analyzertest.Stub[*emptypb.Empty] {
	s := newStub(name, deps...)
	s.GenerateWorkFunc = func(context.Context, *emptypb.Empty, analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
		return tasks, nil
	}
	return s
}

// newControlStub creates an analyzer.Analyzer[*pb.Control] for per-control
// fan-out specs. Its Inputs() are the controls GenerateWork was called with.
func newControlStub(name string) *analyzertest.Stub[*pb.Control] {
	return newStubOf[*pb.Control](name, &pb.Control{})
}

// engineTestDispatcher records Dispatch calls for engine test assertions.
type engineTestDispatcher struct {
	mu          sync.Mutex
	dispatches  []engineDispatchCall
	dispatchErr error
}

type engineDispatchCall struct {
	tasks        []analyzer.Task
	taskType     natsbus.TaskType
	jobID        string
	collectionID string
}

func (d *engineTestDispatcher) Dispatch(_ context.Context, tasks []analyzer.Task, taskType natsbus.TaskType, jobID, collectionID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dispatchErr != nil {
		return d.dispatchErr
	}
	d.dispatches = append(d.dispatches, engineDispatchCall{tasks: tasks, taskType: taskType, jobID: jobID, collectionID: collectionID})
	return nil
}

func (d *engineTestDispatcher) Redispatch(_ context.Context, _ analyzer.Task, _ natsbus.TaskType, _, _ string, _ int) error {
	return nil
}

func (d *engineTestDispatcher) dispatchCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.dispatches)
}

// engineTestCollector returns configurable results for engine tests.
type engineTestCollector struct {
	mu         sync.Mutex
	collects   []analysis.CollectRequest
	resultsFn  func(req analysis.CollectRequest) ([]analyzer.TaskResult, error)
	prepareErr error
}

func (c *engineTestCollector) PrepareCollect(ctx context.Context, req analysis.CollectRequest) (*analysis.CollectionHandle, error) {
	// Test mock: record the collect request and return a handle that carries the request for AwaitResults.
	c.mu.Lock()
	defer c.mu.Unlock()
	c.collects = append(c.collects, req)

	if c.prepareErr != nil {
		return nil, c.prepareErr
	}

	// Return a handle that carries the request so AwaitResults can generate results.
	return &analysis.CollectionHandle{
		Req: req,
	}, nil
}

func (c *engineTestCollector) AwaitResults(ctx context.Context, handle *analysis.CollectionHandle) ([]analyzer.TaskResult, error) {
	// Test mock: generate results based on the request in the handle.
	req := handle.Req
	if c.resultsFn != nil {
		return c.resultsFn(req)
	}
	// Default: return success for all expected IDs.
	results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
	for i, id := range req.ExpectedIDs {
		results[i] = analyzer.TaskResult{TaskID: id, TaskType: string(req.TaskType)}
	}
	return results, nil
}

func (c *engineTestCollector) collectCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.collects)
}

// engineTestReporter is a StageReporter whose ReportStageCompleted can be
// forced to fail, simulating a durable-persistence failure. Started/Failed
// reports always succeed.
type engineTestReporter struct {
	completedErr error
}

func (r *engineTestReporter) ReportStageStarted(context.Context, string, string) error { return nil }

func (r *engineTestReporter) ReportStageCompleted(context.Context, string, string, *analyzer.Output) error {
	return r.completedErr
}

func (r *engineTestReporter) ReportStageFailed(context.Context, string, string, error) error {
	return nil
}

// validCfg returns a valid EngineConfig for tests.
func validCfg() config.EngineConfig {
	return config.EngineConfig{
		TaskTimeout:    5 * time.Minute,
		SuccessTimeout: 10 * time.Minute,
		MaxRetries:     3,
		RetryBackoff:   time.Second,
	}
}

// allTaskTypes returns task type mappings for all standard analyzer names.
func allTaskTypes() map[string]natsbus.TaskType {
	return map[string]natsbus.TaskType{
		"classify":     natsbus.TaskClassify,
		"embedding":    natsbus.TaskEmbed,
		"relationship": natsbus.TaskRelate,
		"requires":     natsbus.TaskRequires,
		"artifacts":    natsbus.TaskArtifacts,
	}
}

// makeTasks creates N tasks with sequential IDs for the given analyzer.
func makeTasks(analyzerName string, count int) []analyzer.Task {
	payload, _ := structpb.NewStruct(map[string]interface{}{"source": analyzerName})
	tasks := make([]analyzer.Task, count)
	for i := range count {
		tasks[i] = analyzer.Task{
			TaskID:   fmt.Sprintf("%s-task-%d", analyzerName, i),
			TaskType: analyzerName,
			Payload:  payload,
		}
	}
	return tasks
}

var _ = Describe("Engine", func() {

	var (
		registry   *analyzer.Registry
		dispatcher *engineTestDispatcher
		collector  *engineTestCollector
		ctx        context.Context
	)

	BeforeEach(func() {
		registry = analyzer.NewRegistry()
		dispatcher = &engineTestDispatcher{}
		collector = &engineTestCollector{}
		ctx, _ = tenant.WithTenant(context.Background(), "test-tenant")
	})

	// =================================================================
	// HAPPY PATH
	// =================================================================

	Describe("Happy path", func() {

		It("executes a single analyzer with no dependencies", func() {
			tasks := makeTasks("classify", 2)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-001",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(result.Failed).To(BeEmpty())
			Expect(result.Skipped).To(BeEmpty())
			Expect(result.Outputs).To(HaveKey("classify"))
			Expect(dispatcher.dispatchCount()).To(Equal(1))
			Expect(collector.collectCount()).To(Equal(1))
		})

		It("executes a multi-level DAG in level order", func() {
			// A (level 0) → B (level 1) → C (level 2)
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("aaa", makeTasks("aaa", 1)))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("bbb", makeTasks("bbb", 1), "aaa"))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("ccc", makeTasks("ccc", 1), "bbb"))).To(Succeed())

			taskTypes := map[string]natsbus.TaskType{
				"aaa": natsbus.TaskClassify,
				"bbb": natsbus.TaskEmbed,
				"ccc": natsbus.TaskRelate,
			}

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), taskTypes)

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-dag",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("aaa", "bbb", "ccc"))
			Expect(result.Failed).To(BeEmpty())
			Expect(result.Skipped).To(BeEmpty())
			Expect(dispatcher.dispatchCount()).To(Equal(3))
		})

		It("executes within-level analyzers in parallel", func() {
			// Two independent analyzers at level 0.
			var callOrder atomic.Int64

			stubA := newStub("artifacts")
			stubA.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				callOrder.Add(1)
				return makeTasks("artifacts", 1), nil
			}
			stubB := newStub("classify")
			stubB.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				callOrder.Add(1)
				return makeTasks("classify", 1), nil
			}

			Expect(analyzer.Register[*emptypb.Empty](registry, stubA)).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry, stubB)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-parallel",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("artifacts", "classify"))
			Expect(callOrder.Load()).To(BeNumerically("==", 2))
		})

		It("runs a subset of analyzers when AnalyzerNames is specified", func() {
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("classify", makeTasks("classify", 1)))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("embedding", makeTasks("embedding", 1), "classify"))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("artifacts", makeTasks("artifacts", 1)))).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID:         "job-subset",
				AnalyzerNames: []string{"embedding"},
				Input:         &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			// embedding depends on classify, so both should run.
			Expect(result.Completed).To(ConsistOf("classify", "embedding"))
			// artifacts should not appear at all.
			Expect(result.Completed).NotTo(ContainElement("artifacts"))
			Expect(result.Skipped).NotTo(ContainElement("artifacts"))
		})
	})

	// =================================================================
	// ERROR HANDLING
	// =================================================================

	Describe("Error handling", func() {

		It("records partial results when some tasks fail", func() {
			tasks := makeTasks("classify", 3)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			// Collector returns one success and two failures.
			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				return []analyzer.TaskResult{
					{TaskID: req.ExpectedIDs[0], TaskType: "classify"},
					{TaskID: req.ExpectedIDs[1], TaskType: "classify", Error: fmt.Errorf("task_failed")},
					{TaskID: req.ExpectedIDs[2], TaskType: "classify", Error: fmt.Errorf("task_failed")},
				}, nil
			}

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-partial",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(result.Failed).To(BeEmpty())
			Expect(result.Outputs["classify"].Metadata["incomplete"]).To(Equal("true"))
			Expect(result.Outputs["classify"].Metadata["failed_tasks"]).To(Equal("2"))
		})

		It("fails the analyzer, with an actionable message, when any task got no answer within max_tokens and max_truncated_rate is 0", func() {
			tasks := makeTasks("classify", 3)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			truncated := fmt.Errorf("task_output_truncated: %w", llmclient.ErrOutputTruncated)
			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				return []analyzer.TaskResult{
					{TaskID: req.ExpectedIDs[0], TaskType: "classify"},
					{TaskID: req.ExpectedIDs[1], TaskType: "classify", Error: truncated},
					{TaskID: req.ExpectedIDs[2], TaskType: "classify", Error: fmt.Errorf("task_failed")},
				}, nil
			}

			cfg := validCfg()
			cfg.MaxTruncatedRate = 0
			engine := analysis.New(registry, dispatcher, collector, cfg, allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-trunc",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Completed).To(BeEmpty())
			Expect(result.Outputs).NotTo(HaveKey("classify"), "no partial output is kept")
			stageErr := result.Errors["classify"]
			Expect(stageErr).To(MatchError(llmclient.ErrOutputTruncated))
			var se *analysis.StageError
			Expect(errors.As(stageErr, &se)).To(BeTrue())
			Expect(se.Analyzer).To(Equal("classify"))
			Expect(se.Error()).To(ContainSubstring(`Stage "classify" stopped`))
			Expect(se.Error()).To(ContainSubstring("1 of 3 tasks got no answer from the model"))
			Expect(se.Error()).To(ContainSubstring("analysis.classification.max_tokens"))
			Expect(se.Error()).To(ContainSubstring("reasoning"))
			Expect(se.Error()).To(ContainSubstring("crosscodex run retry --from-failure job-trunc"))
			Expect(se.Error()).NotTo(ContainSubstring("task_output_truncated"), "the message is written for the tenant")
		})

		Describe("analysis.engine.max_truncated_rate", func() {
			truncated := fmt.Errorf("task_output_truncated: %w", llmclient.ErrOutputTruncated)

			// run executes a classify stage of total tasks whose first
			// truncatedTasks got no answer within max_tokens and the rest
			// succeeded, at rate, and returns the result, the results the
			// analyzer aggregated (nil when Aggregate was not called) and
			// the engine's log.
			run := func(total, truncatedTasks int, rate float64) (*analysis.ExecutionResult, []analyzer.TaskResult, string) {
				stub := newStubWithTasks("classify", makeTasks("classify", total))
				var aggregated []analyzer.TaskResult
				stub.AggregateFunc = func(_ context.Context, results []analyzer.TaskResult) (*analyzer.Output, error) {
					aggregated = append([]analyzer.TaskResult{}, results...)
					return &analyzer.Output{AnalyzerName: "classify", Metadata: map[string]string{}}, nil
				}
				Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())
				collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
					results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
					for i, id := range req.ExpectedIDs {
						results[i] = analyzer.TaskResult{TaskID: id, TaskType: "classify"}
						if i < truncatedTasks {
							results[i].Error = truncated
						}
					}
					return results, nil
				}
				cfg := validCfg()
				cfg.MaxTruncatedRate = rate
				logs := gbytes.NewBuffer()
				engine := analysis.New(registry, dispatcher, collector, cfg, allTaskTypes(),
					analysis.WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
				result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-rate", Input: &emptypb.Empty{}})
				Expect(err).NotTo(HaveOccurred())
				return result, aggregated, string(logs.Contents())
			}

			It("stops the stage, with an actionable message and no output, when more than the rate truncated", func() {
				result, aggregated, _ := run(20, 2, 0.05)

				Expect(result.Failed).To(ConsistOf("classify"))
				Expect(result.Completed).To(BeEmpty())
				Expect(result.Outputs).NotTo(HaveKey("classify"), "no partial output is kept")
				Expect(aggregated).To(BeNil(), "the answered tasks are not aggregated")
				stageErr := result.Errors["classify"]
				Expect(stageErr).To(MatchError(llmclient.ErrOutputTruncated))
				msg := stageErr.Error()
				Expect(msg).To(ContainSubstring(`Stage "classify" stopped: 2 of 20 tasks got no answer from the model within their max_tokens budget`))
				Expect(msg).To(ContainSubstring("more than the 0.05 share analysis.engine.max_truncated_rate allows"))
				Expect(msg).To(ContainSubstring("analysis.classification.max_tokens"))
				Expect(msg).To(ContainSubstring("crosscodex run retry --from-failure job-rate"))
			})

			It("leaves tasks no model was asked about out of the share, so they cannot hide a budget that is too small", func() {
				tasks := makeTasks("classify", 20)
				for i := range 10 {
					tasks[i].PreBuiltResult = true
				}
				Expect(analyzer.Register[*emptypb.Empty](registry, newStubWithTasks("classify", tasks))).To(Succeed())
				collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
					results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
					for i, id := range req.ExpectedIDs {
						results[i] = analyzer.TaskResult{TaskID: id, TaskType: "classify"}
					}
					results[0].Error = truncated
					return results, nil
				}
				cfg := validCfg()
				cfg.MaxTruncatedRate = 0.05
				engine := analysis.New(registry, dispatcher, collector, cfg, allTaskTypes())
				result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-skips", Input: &emptypb.Empty{}})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Failed).To(ConsistOf("classify"))
				Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("1 of 10 tasks got no answer from the model")))
			})

			It("completes the stage on the answered tasks, flagged incomplete, when exactly the rate truncated", func() {
				result, aggregated, logs := run(20, 1, 0.05)

				Expect(result.Failed).To(BeEmpty())
				Expect(result.Completed).To(ConsistOf("classify"))
				Expect(aggregated).To(HaveLen(19))
				for _, r := range aggregated {
					Expect(r.Error).NotTo(HaveOccurred())
				}
				Expect(result.Outputs["classify"].Metadata["incomplete"]).To(Equal("true"))
				Expect(result.Outputs["classify"].Metadata["failed_tasks"]).To(Equal("1"))
				Expect(logs).To(ContainSubstring("level=WARN"))
				Expect(logs).To(ContainSubstring("analyzer=classify job_id=job-rate truncated_tasks=1 tasks=20 max_truncated_rate=0.05"))
			})

			It("logs nothing about truncation when no task truncated", func() {
				result, _, logs := run(20, 0, 0.05)

				Expect(result.Completed).To(ConsistOf("classify"))
				Expect(logs).NotTo(ContainSubstring("truncated_tasks"))
			})
		})

		It("marks analyzer as failed when all tasks fail", func() {
			tasks := makeTasks("classify", 2)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				return []analyzer.TaskResult{
					{TaskID: req.ExpectedIDs[0], TaskType: "classify", Error: fmt.Errorf("task_failed")},
					{TaskID: req.ExpectedIDs[1], TaskType: "classify", Error: fmt.Errorf("task_failed")},
				}, nil
			}

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-all-fail",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Completed).To(BeEmpty())
			Expect(result.Errors).To(HaveKey("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("all 2 tasks failed")))
		})

		It("marks analyzer as failed and skips dependents on GenerateWork error", func() {
			failingStub := newStub("classify")
			failingStub.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return nil, fmt.Errorf("model unavailable")
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, failingStub)).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("embedding", makeTasks("embedding", 1), "classify"))).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-genwork-err",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Skipped).To(ConsistOf("embedding"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("GenerateWork failed")))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("model unavailable")))
			Expect(dispatcher.dispatchCount()).To(Equal(0))
		})

		It("marks analyzer as failed on Dispatch error", func() {
			tasks := makeTasks("classify", 1)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			dispatcher.dispatchErr = fmt.Errorf("NATS connection lost")

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-dispatch-err",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("dispatch failed")))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("NATS connection lost")))
		})

		It("passes WithStageTimeout to every collection as its StageTimeout", func() {
			tasks := makeTasks("classify", 1)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector, validCfg(), allTaskTypes(),
				analysis.WithStageTimeout(24*time.Hour))
			_, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-stage-cap", Input: &emptypb.Empty{}})
			Expect(err).NotTo(HaveOccurred())

			Expect(collector.collectCount()).To(Equal(1))
			Expect(collector.collects[0].StageTimeout).To(Equal(24 * time.Hour))
			Expect(collector.collects[0].Timeout).To(Equal(validCfg().TaskTimeout))
			Expect(collector.collects[0].SuccessTimeout).To(Equal(validCfg().SuccessTimeout))
		})

		DescribeTable("fails the analyzer, with an actionable llm_unavailable message, when its collection got no successful result within success_timeout",
			func(lastSuccess time.Time, since string) {
				tasks := makeTasks("classify", 3)
				stub := newStubWithTasks("classify", tasks)
				Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())
				collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
					return []analyzer.TaskResult{
						{TaskID: req.ExpectedIDs[0], TaskType: "classify", Error: fmt.Errorf("%w: %w", analysis.ErrRetryExhausted, errors.New("task_timeout"))},
					}, fmt.Errorf("await results: %w", &analysis.NoSuccessError{
						JobID: req.JobID, Window: 10 * time.Minute, Failures: 7,
						LastSuccess: lastSuccess, LastError: errors.New("task_timeout"),
					})
				}

				engine := analysis.New(registry, dispatcher, collector, validCfg(), allTaskTypes())
				result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-dark", Input: &emptypb.Empty{}})

				Expect(err).NotTo(HaveOccurred())
				Expect(result.Failed).To(ConsistOf("classify"))
				Expect(result.Outputs).NotTo(HaveKey("classify"))
				stageErr := result.Errors["classify"]
				Expect(stageErr).To(MatchError(analysis.ErrNoSuccessfulResult))
				var se *analysis.StageError
				Expect(errors.As(stageErr, &se)).To(BeTrue())
				Expect(se.Analyzer).To(Equal("classify"))
				Expect(se.Sentinel).To(Equal(analysis.ErrNoSuccessfulResult))
				msg := se.Error()
				Expect(msg).To(ContainSubstring(`Stage "classify" stopped: it received only failed task results, and no successful one, for 10m0s`))
				Expect(msg).To(ContainSubstring("7 task results failed since " + since + ", the last with error task_timeout"))
				Expect(msg).To(ContainSubstring("(error class llm_unavailable)"))
				Expect(msg).To(ContainSubstring("Either the LLM gateway or model server is not answering, or the model answers but its answers fail"))
				Expect(msg).To(ContainSubstring("If the gateway or model server is down or unreachable, check it"))
				Expect(msg).To(ContainSubstring("If the model answers but its answers fail, give your operator job ID job-dark"))
				Expect(msg).To(ContainSubstring(`"crosscodex run retry --from-failure job-dark"`))
				Expect(msg).To(ContainSubstring("raise analysis.engine.success_timeout"))
				Expect(msg).NotTo(ContainSubstring("await results"), "the message is written for the tenant")
			},
			Entry("naming the stage start when no task succeeded", time.Time{}, "the stage started"),
			Entry("naming the last success when one did",
				time.Date(2026, 11, 12, 2, 5, 0, 0, time.FixedZone("x", 3600)), "the last success at 2026-11-12T01:05:00Z"),
		)

		It("fails the analyzer with the truncation class and advice when the last failure before success_timeout was a truncated answer", func() {
			tasks := makeTasks("classify", 3)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())
			truncated := fmt.Errorf("task_output_truncated: %w", llmclient.ErrOutputTruncated)
			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				return []analyzer.TaskResult{
					{TaskID: req.ExpectedIDs[0], TaskType: "classify", Error: truncated},
					{TaskID: req.ExpectedIDs[1], TaskType: "classify", Error: truncated},
				}, &analysis.NoSuccessError{
					JobID: req.JobID, Window: 10 * time.Minute, Failures: 2, LastError: truncated,
				}
			}

			cfg := validCfg()
			cfg.MaxTruncatedRate = 0.05
			engine := analysis.New(registry, dispatcher, collector, cfg, allTaskTypes())
			result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-trunc-dark", Input: &emptypb.Empty{}})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			stageErr := result.Errors["classify"]
			Expect(stageErr).To(MatchError(llmclient.ErrOutputTruncated))
			Expect(stageErr).NotTo(MatchError(analysis.ErrNoSuccessfulResult))
			Expect(stageErr.Error()).To(ContainSubstring("2 of 2 tasks got no answer from the model within their max_tokens budget"))
			Expect(stageErr.Error()).To(ContainSubstring("analysis.classification.max_tokens"))
		})

		It("fails the analyzer as llm_unavailable when the last failure before success_timeout was a truncated answer but no more than max_truncated_rate of the results were", func() {
			tasks := makeTasks("classify", 25)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())
			truncated := fmt.Errorf("task_output_truncated: %w", llmclient.ErrOutputTruncated)
			timedOut := fmt.Errorf("task_timeout: %w", llmclient.ErrTimeout)
			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				results := make([]analyzer.TaskResult, 20)
				for i := range results {
					results[i] = analyzer.TaskResult{TaskID: req.ExpectedIDs[i], TaskType: "classify", Error: timedOut}
				}
				results[19].Error = truncated
				return results, &analysis.NoSuccessError{
					JobID: req.JobID, Window: 10 * time.Minute, Failures: 20, LastError: truncated,
				}
			}

			cfg := validCfg()
			cfg.MaxTruncatedRate = 0.05
			engine := analysis.New(registry, dispatcher, collector, cfg, allTaskTypes())
			result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-dark-rare", Input: &emptypb.Empty{}})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Outputs).NotTo(HaveKey("classify"))
			stageErr := result.Errors["classify"]
			Expect(stageErr).To(MatchError(analysis.ErrNoSuccessfulResult))
			Expect(stageErr).NotTo(MatchError(llmclient.ErrOutputTruncated))
			Expect(stageErr.Error()).To(ContainSubstring("(error class llm_unavailable)"))
		})

		It("never collects a stage with no tasks, so success_timeout cannot fail it", func() {
			stub := newStubWithTasks("classify", nil)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())
			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				return nil, &analysis.NoSuccessError{JobID: req.JobID, Window: time.Minute}
			}

			engine := analysis.New(registry, dispatcher, collector, validCfg(), allTaskTypes())
			result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-empty", Input: &emptypb.Empty{}})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(collector.collectCount()).To(BeZero())
		})

		It("releases the collection's subscriptions when Dispatch fails", func() {
			tasks := makeTasks("classify", 1)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())
			dispatcher.dispatchErr = fmt.Errorf("NATS connection lost")
			bus := &natsbustest.Fake{}

			engine := analysis.New(registry, dispatcher, analysis.NewNATSCollector(bus),
				validCfg(), allTaskTypes(), analysis.WithStageTimeout(time.Hour))
			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-dispatch-leak",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("dispatch failed")))
			subs := bus.Subscriptions()
			Expect(subs).To(HaveLen(2), "a result and a worker progress subscription")
			for _, s := range subs {
				Expect(s.Unsubscribed()).To(BeTrue(), "subscription to %s leaked", s.Subject)
			}
		})

		It("marks analyzer as failed on PrepareCollect error without dispatching", func() {
			tasks := makeTasks("classify", 1)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			collector.prepareErr = fmt.Errorf("subscribe failed")

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-prepare-err",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("prepare collect failed")))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("subscribe failed")))

			// PrepareCollect must run BEFORE Dispatch: when it fails, no task is
			// ever dispatched. This locks the ordering the two-phase refactor
			// exists to guarantee (subscribe before publish).
			Expect(dispatcher.dispatchCount()).To(Equal(0))
		})

		It("marks analyzer as failed and skips dependents on Aggregate error", func() {
			tasks := makeTasks("classify", 1)
			failingStub := newStub("classify")
			failingStub.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return tasks, nil
			}
			failingStub.AggregateFunc = func(_ context.Context, _ []analyzer.TaskResult) (*analyzer.Output, error) {
				return nil, fmt.Errorf("aggregation logic error")
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, failingStub)).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("embedding", makeTasks("embedding", 1), "classify"))).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-aggregate-err",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Skipped).To(ConsistOf("embedding"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("Aggregate failed")))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("aggregation logic error")))
		})

		It("returns ErrUnknownTaskType before any dispatch when mapping is missing", func() {
			stub := newStubWithTasks("classify", makeTasks("classify", 1))
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			// Empty task types map — no mapping for "classify".
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), map[string]natsbus.TaskType{})

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-no-tasktype",
				Input: &emptypb.Empty{},
			})

			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, analysis.ErrUnknownTaskType)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("classify"))
			Expect(result).To(BeNil())
			Expect(dispatcher.dispatchCount()).To(Equal(0))
		})
	})

	// =================================================================
	// EDGE CASES
	// =================================================================

	Describe("Edge cases", func() {

		It("returns empty result when registry is empty", func() {
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-empty",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(BeEmpty())
			Expect(result.Failed).To(BeEmpty())
			Expect(result.Skipped).To(BeEmpty())
			Expect(dispatcher.dispatchCount()).To(Equal(0))
		})

		It("handles zero tasks from GenerateWork by skipping dispatch", func() {
			// Stub that returns zero tasks (newStubOf defaults GenerateWorkFunc to no tasks).
			stub := newStub("classify")
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-zero-tasks",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(result.Outputs["classify"].Metadata["tasks"]).To(Equal("0"))
			Expect(dispatcher.dispatchCount()).To(Equal(0))
			Expect(collector.collectCount()).To(Equal(0))
		})

		It("returns partial result and context.Canceled on cancellation", func() {
			// Level 0: classify (completes immediately)
			// Level 1: embedding (blocks until context is cancelled)
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("classify", makeTasks("classify", 1)))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("embedding", makeTasks("embedding", 1), "classify"))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("relationship", makeTasks("relationship", 1), "embedding"))).To(Succeed())

			taskTypes := map[string]natsbus.TaskType{
				"classify":     natsbus.TaskClassify,
				"embedding":    natsbus.TaskEmbed,
				"relationship": natsbus.TaskRelate,
			}

			cancelCtx, cancel := context.WithCancel(ctx)

			// Collector blocks on embedding until context is cancelled.
			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				if req.TaskType == natsbus.TaskEmbed {
					cancel() // Cancel context when embedding collect starts.
					return nil, context.Canceled
				}
				results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
				for i, id := range req.ExpectedIDs {
					results[i] = analyzer.TaskResult{TaskID: id, TaskType: string(req.TaskType)}
				}
				return results, nil
			}

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), taskTypes)

			result, err := engine.Execute(cancelCtx, analysis.ExecutionRequest{
				JobID: "job-cancel",
				Input: &emptypb.Empty{},
			})

			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, context.Canceled)).To(BeTrue())
			Expect(result).NotTo(BeNil())
			Expect(result.Completed).To(ContainElement("classify"))
			// relationship should be in Skipped (subsequent level, never started).
			Expect(result.Skipped).To(ContainElement("relationship"))
		})
	})

	// =================================================================
	// NEGATIVE PATH
	// =================================================================

	Describe("Negative path", func() {

		DescribeTable("rejects invalid ExecutionRequests with actionable errors",
			func(makeCtx func() context.Context, req analysis.ExecutionRequest, sentinel error, substr string) {
				engine := analysis.New(registry, dispatcher, collector,
					validCfg(), allTaskTypes())

				result, err := engine.Execute(makeCtx(), req)

				// 1. Error returned.
				Expect(err).To(HaveOccurred())
				// 2. Error is actionable.
				Expect(errors.Is(err, sentinel)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring(substr))
				// 3. Result state is consistent.
				Expect(result).To(BeNil())
				Expect(dispatcher.dispatchCount()).To(Equal(0))
			},
			Entry("missing tenant context",
				context.Background,
				analysis.ExecutionRequest{JobID: "job-1", Input: &emptypb.Empty{}},
				analysis.ErrNoTenant, "tenant"),
			Entry("empty job ID",
				func() context.Context { return ctx },
				analysis.ExecutionRequest{JobID: "", Input: &emptypb.Empty{}},
				analysis.ErrEmptyJobID, "job ID"),
			Entry("nil input",
				func() context.Context { return ctx },
				analysis.ExecutionRequest{JobID: "job-1", Input: nil},
				analysis.ErrNilInput, "input"),
		)

		It("returns actionable error with analyzer context for GenerateWork failure", func() {
			failing := newStub("classify")
			failing.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return nil, fmt.Errorf("model not found")
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, failing)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-genwork-neg",
				Input: &emptypb.Empty{},
			})

			// 1. No top-level error (analyzer failure is recorded in result).
			Expect(err).NotTo(HaveOccurred())

			// 2. Error is actionable and contains context.
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("classify")))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("GenerateWork failed")))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("model not found")))
			Expect(errors.Is(result.Errors["classify"], analysis.ErrAnalyzerFailed)).To(BeTrue())

			// 3. State is consistent.
			Expect(result.Completed).To(BeEmpty())
		})

		It("returns actionable error for all-tasks-failed case", func() {
			tasks := makeTasks("classify", 3)
			stub := newStubWithTasks("classify", tasks)
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			collector.resultsFn = func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
				results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
				for i, id := range req.ExpectedIDs {
					results[i] = analyzer.TaskResult{
						TaskID:   id,
						TaskType: "classify",
						Error:    fmt.Errorf("task_failed"),
					}
				}
				return results, nil
			}

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-all-fail-neg",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("all 3 tasks failed")))
			Expect(errors.Is(result.Errors["classify"], analysis.ErrAnalyzerFailed)).To(BeTrue())
			Expect(result.Completed).To(BeEmpty())
		})
	})

	// =================================================================
	// DEPENDENCY GATING
	// =================================================================

	Describe("Dependency gating", func() {

		It("skips analyzer when a dependency failed", func() {
			failing := newStub("classify")
			failing.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return nil, fmt.Errorf("forced failure")
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, failing)).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("embedding", makeTasks("embedding", 1), "classify"))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("relationship", makeTasks("relationship", 1), "embedding"))).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-dep-gate",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Skipped).To(ConsistOf("embedding", "relationship"))
			Expect(result.Completed).To(BeEmpty())
		})
	})

	// =================================================================
	// TWO-PASS COMPLETEDOUTPUTS PRE-SEEDING
	// =================================================================

	Describe("Two-pass CompletedOutputs pre-seeding", func() {

		It("does not re-dispatch a pre-seeded analyzer and lets its dependent proceed", func() {
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("embedding", makeTasks("embedding", 1)))).To(Succeed())
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("relationship", makeTasks("relationship", 1), "embedding"))).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			preSeeded := &analyzer.Output{AnalyzerName: "embedding", ResultData: []byte(`[]`)}

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID:            "job-preseed",
				AnalyzerNames:    []string{"relationship"},
				Input:            &emptypb.Empty{},
				CompletedOutputs: map[string]*analyzer.Output{"embedding": preSeeded},
			})

			Expect(err).NotTo(HaveOccurred())
			// embedding must not be dispatched/collected again -- only
			// relationship should appear in the dispatch log.
			Expect(dispatcher.dispatches).To(HaveLen(1))
			Expect(dispatcher.dispatches[0].taskType).To(Equal(natsbus.TaskRelate))
			// relationship (which depends on embedding) must proceed, not be skipped.
			Expect(result.Completed).To(ContainElement("relationship"))
			Expect(result.Skipped).To(BeEmpty())
			Expect(result.Outputs["embedding"]).To(Equal(preSeeded))
		})
	})

	// =================================================================
	// ANALYZER CONFIG FORWARDING
	// =================================================================

	Describe("Analyzer config forwarding", func() {

		It("passes per-analyzer config to GenerateWorkFromProto", func() {
			var receivedCfg analyzer.AnalyzerConfig

			configStub := newStub("classify")
			configStub.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, cfg analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				receivedCfg = cfg
				return makeTasks("classify", 1), nil
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, configStub)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			_, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-config",
				Input: &emptypb.Empty{},
				AnalyzerConfig: map[string]analyzer.AnalyzerConfig{
					"classify": {Parameters: map[string]string{"model": "qwen3:8b"}},
				},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(receivedCfg.Parameters["model"]).To(Equal("qwen3:8b"))
		})
	})

	// =================================================================
	// PERSISTENCE-FAILURE PROPAGATION
	// =================================================================
	//
	// ReportStageCompleted returns an error when a non-empty result fails to
	// durably persist. An analyzer must NOT be marked completed in that case,
	// or resume/candidate-generation logic would proceed against data that was
	// never committed. Both executeAnalyzer completion paths (normal success
	// and the zero-tasks early return) must fail the analyzer instead.

	Describe("Persistence-failure propagation", func() {

		It("fails the analyzer when ReportStageCompleted errors on the normal-success path", func() {
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("classify", makeTasks("classify", 1)))).To(Succeed())

			reporter := &engineTestReporter{completedErr: errors.New("db persist failed")}
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes(), analysis.WithStageReporter(reporter))

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-persist-fail",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Completed).NotTo(ContainElement("classify"))
			Expect(result.Outputs).NotTo(HaveKey("classify"))
			Expect(result.Errors).To(HaveKey("classify"))
		})

		It("fails the analyzer when ReportStageCompleted errors on the zero-tasks path", func() {
			// GenerateWork returns no tasks, exercising the zero-tasks early return.
			Expect(analyzer.Register[*emptypb.Empty](registry, newStub("classify"))).To(Succeed())

			reporter := &engineTestReporter{completedErr: errors.New("db persist failed")}
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes(), analysis.WithStageReporter(reporter))

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-persist-fail-zero",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Completed).NotTo(ContainElement("classify"))
			Expect(result.Outputs).NotTo(HaveKey("classify"))
			Expect(result.Errors).To(HaveKey("classify"))
		})

		It("fails the analyzer when its completion event is not stored", func() {
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("classify", makeTasks("classify", 1)))).To(Succeed())

			bus := &natsbustest.Fake{PublishDurableFunc: func(context.Context, string, []byte, map[string][]string) error {
				return fmt.Errorf("%w: %w", natsbus.ErrPublishFailed, natsbus.ErrNotStored)
			}}
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes(), analysis.WithStageReporter(analysis.NewNATSStageReporter(bus)))

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-event-not-stored",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Completed).NotTo(ContainElement("classify"))
			Expect(result.Outputs).NotTo(HaveKey("classify"))
			Expect(result.Errors).To(HaveKey("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("classify")))
			Expect(result.Errors["classify"]).To(MatchError(natsbus.ErrNotStored))
		})

		It("publishes stage.completed durably and stage.started over core NATS", func() {
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("classify", makeTasks("classify", 1)))).To(Succeed())

			bus := &natsbustest.Fake{}
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes(), analysis.WithStageReporter(analysis.NewNATSStageReporter(bus)))

			_, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-durable", Input: &emptypb.Empty{}})
			Expect(err).NotTo(HaveOccurred())

			started, err := natsbus.PipelineStageSubject("test-tenant", "job-durable", natsbus.StageStarted)
			Expect(err).NotTo(HaveOccurred())
			completed, err := natsbus.PipelineStageSubject("test-tenant", "job-durable", natsbus.StageCompleted)
			Expect(err).NotTo(HaveOccurred())
			durableBySubject := map[string]bool{}
			for _, p := range bus.Published() {
				durableBySubject[p.Subject] = p.Durable
			}
			Expect(durableBySubject).To(HaveKeyWithValue(started, false))
			Expect(durableBySubject).To(HaveKeyWithValue(completed, true))
		})

		It("completes the analyzer normally when ReportStageCompleted succeeds", func() {
			Expect(analyzer.Register[*emptypb.Empty](registry,
				newStubWithTasks("classify", makeTasks("classify", 1)))).To(Succeed())

			reporter := &engineTestReporter{completedErr: nil}
			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes(), analysis.WithStageReporter(reporter))

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-persist-ok",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(result.Failed).To(BeEmpty())
			Expect(result.Outputs).To(HaveKey("classify"))
		})
	})

	// =================================================================
	// PER-CONTROL FAN-OUT
	// =================================================================
	//
	// Every real analyzer is registered as Analyzer[*pb.Control]. When
	// ExecutionRequest.Controls is set, executeAnalyzer must call
	// GenerateWork once per control and concatenate the resulting task
	// slices into a single Dispatch/Collect/Aggregate cycle.

	Describe("Per-control fan-out", func() {

		It("calls GenerateWork once per control and concatenates tasks into a single dispatch/collect", func() {
			mock := newControlStub("classify")
			mock.GenerateWorkFunc = func(_ context.Context, input *pb.Control, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				payload, _ := structpb.NewStruct(map[string]interface{}{"control": input.GetControlId()})
				return []analyzer.Task{{
					TaskID:   "mock-" + input.GetControlId(),
					TaskType: "classify",
					Payload:  payload,
				}}, nil
			}
			Expect(analyzer.Register[*pb.Control](registry, mock)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-fanout",
				Controls: []*pb.Control{
					{ControlId: "AC-1"},
					{ControlId: "AC-2"},
				},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(result.Failed).To(BeEmpty())

			calls := mock.Inputs()
			Expect(calls).To(HaveLen(2))
			Expect([]string{calls[0].GetControlId(), calls[1].GetControlId()}).To(ConsistOf("AC-1", "AC-2"))

			// Dispatch and Collect are each called exactly once, over the
			// combined two-task set -- not once per control.
			Expect(dispatcher.dispatchCount()).To(Equal(1))
			Expect(dispatcher.dispatches[0].tasks).To(HaveLen(2))
			Expect(collector.collectCount()).To(Equal(1))
		})

		It("fails the analyzer without dispatching when a per-control GenerateWork call errors", func() {
			mock := newControlStub("classify")
			mock.GenerateWorkFunc = func(_ context.Context, input *pb.Control, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				if input.GetControlId() == "AC-2" {
					return nil, fmt.Errorf("model unavailable for AC-2")
				}
				return []analyzer.Task{{TaskID: "mock-" + input.GetControlId(), TaskType: "classify"}}, nil
			}
			Expect(analyzer.Register[*pb.Control](registry, mock)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-fanout-err",
				Controls: []*pb.Control{
					{ControlId: "AC-1"},
					{ControlId: "AC-2"},
				},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Failed).To(ConsistOf("classify"))
			Expect(result.Errors["classify"]).To(MatchError(ContainSubstring("model unavailable for AC-2")))
			Expect(dispatcher.dispatchCount()).To(Equal(0))
		})

		It("makes CatalogID available to Aggregate via context", func() {
			var observedCatalogID string
			var observedOK bool

			mock := newControlStub("classify")
			mock.GenerateWorkFunc = func(_ context.Context, input *pb.Control, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return []analyzer.Task{{TaskID: "mock-" + input.GetControlId(), TaskType: "classify"}}, nil
			}
			mock.AggregateFunc = func(ctx context.Context, results []analyzer.TaskResult) (*analyzer.Output, error) {
				observedCatalogID, observedOK = analyzer.CatalogIDFromContext(ctx)
				return &analyzer.Output{AnalyzerName: "classify", Metadata: map[string]string{}}, nil
			}
			Expect(analyzer.Register[*pb.Control](registry, mock)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID:     "job-fanout-catalog",
				Controls:  []*pb.Control{{ControlId: "AC-1"}},
				CatalogID: "cat-42",
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(observedOK).To(BeTrue())
			Expect(observedCatalogID).To(Equal("cat-42"))
		})

		It("makes each control's own catalog available to Aggregate via context", func() {
			observed := map[string]string{}

			mock := newControlStub("classify")
			mock.GenerateWorkFunc = func(_ context.Context, input *pb.Control, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return []analyzer.Task{{TaskID: "mock-" + input.GetControlId(), TaskType: "classify"}}, nil
			}
			mock.AggregateFunc = func(ctx context.Context, _ []analyzer.TaskResult) (*analyzer.Output, error) {
				for _, id := range []string{"cat-a/AC-1", "cat-b/PR.AA-01", "no-catalog"} {
					if catalogID, ok := analyzer.ControlCatalogFromContext(ctx, id); ok {
						observed[id] = catalogID
					}
				}
				return &analyzer.Output{AnalyzerName: "classify", Metadata: map[string]string{}}, nil
			}
			Expect(analyzer.Register[*pb.Control](registry, mock)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector, validCfg(), allTaskTypes())
			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-fanout-two-catalogs",
				Controls: []*pb.Control{
					{ControlId: "cat-a/AC-1", CatalogId: "cat-a"},
					{ControlId: "cat-b/PR.AA-01", CatalogId: "cat-b"},
					{ControlId: "no-catalog"},
				},
				CatalogID: "cat-a",
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(observed).To(Equal(map[string]string{"cat-a/AC-1": "cat-a", "cat-b/PR.AA-01": "cat-b"}))
		})
	})

	// =================================================================
	// PRE-BUILT RESULTS (SECTION AUTO-SKIP)
	// =================================================================
	//
	// A task with PreBuiltResult=true already carries its final result in
	// Payload (e.g. section auto-skip, which never runs on a worker). The
	// engine must not dispatch it over NATS; it must convert Payload into a
	// TaskResult and feed it to Aggregate alongside collected results.

	Describe("Pre-built results", func() {

		It("does not dispatch pre-built tasks and merges them into Aggregate's input", func() {
			normalPayload, _ := structpb.NewStruct(map[string]interface{}{"work": "yes"})
			preBuilt := &pb.AnalysisResult{
				ResultId:   "pre-built",
				Attributes: map[string]string{"k": "v"},
			}

			var aggregated []analyzer.TaskResult
			stub := newStub("classify")
			stub.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return []analyzer.Task{
					{TaskID: "normal-1", TaskType: "classify", Payload: normalPayload},
					{TaskID: "skip-1", TaskType: "classify", Payload: preBuilt, PreBuiltResult: true},
				}, nil
			}
			stub.AggregateFunc = func(_ context.Context, results []analyzer.TaskResult) (*analyzer.Output, error) {
				aggregated = results
				return &analyzer.Output{AnalyzerName: "classify", Metadata: map[string]string{}}, nil
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-prebuilt-mixed",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))

			// Only the normal task is dispatched/collected.
			Expect(dispatcher.dispatchCount()).To(Equal(1))
			Expect(dispatcher.dispatches[0].tasks).To(HaveLen(1))
			Expect(dispatcher.dispatches[0].tasks[0].TaskID).To(Equal("normal-1"))
			Expect(collector.collectCount()).To(Equal(1))
			Expect(collector.collects[0].ExpectedIDs).To(ConsistOf("normal-1"))

			// Aggregate sees both results: the collected one and the pre-built one.
			Expect(aggregated).To(HaveLen(2))
			var preBuiltResult *analyzer.TaskResult
			for i := range aggregated {
				if aggregated[i].TaskID == "skip-1" {
					preBuiltResult = &aggregated[i]
				}
			}
			Expect(preBuiltResult).NotTo(BeNil())
			Expect(preBuiltResult.TaskType).To(Equal("classify"))
			Expect(preBuiltResult.Error).NotTo(HaveOccurred())
			gotResult, ok := preBuiltResult.Result.(*pb.AnalysisResult)
			Expect(ok).To(BeTrue())
			Expect(gotResult.GetResultId()).To(Equal("pre-built"))
			Expect(gotResult.GetAttributes()).To(HaveKeyWithValue("k", "v"))
		})

		It("never dispatches or collects when all tasks are pre-built", func() {
			preBuilt := &pb.AnalysisResult{ResultId: "only-prebuilt"}

			var aggregated []analyzer.TaskResult
			stub := newStub("classify")
			stub.GenerateWorkFunc = func(_ context.Context, _ *emptypb.Empty, _ analyzer.AnalyzerConfig) ([]analyzer.Task, error) {
				return []analyzer.Task{
					{TaskID: "skip-only", TaskType: "classify", Payload: preBuilt, PreBuiltResult: true},
				}, nil
			}
			stub.AggregateFunc = func(_ context.Context, results []analyzer.TaskResult) (*analyzer.Output, error) {
				aggregated = results
				return &analyzer.Output{AnalyzerName: "classify", Metadata: map[string]string{}}, nil
			}
			Expect(analyzer.Register[*emptypb.Empty](registry, stub)).To(Succeed())

			engine := analysis.New(registry, dispatcher, collector,
				validCfg(), allTaskTypes())

			result, err := engine.Execute(ctx, analysis.ExecutionRequest{
				JobID: "job-prebuilt-only",
				Input: &emptypb.Empty{},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Completed).To(ConsistOf("classify"))
			Expect(dispatcher.dispatchCount()).To(Equal(0))
			Expect(collector.collectCount()).To(Equal(0))

			Expect(aggregated).To(HaveLen(1))
			Expect(aggregated[0].TaskID).To(Equal("skip-only"))
			Expect(aggregated[0].Error).NotTo(HaveOccurred())
			gotResult, ok := aggregated[0].Result.(*pb.AnalysisResult)
			Expect(ok).To(BeTrue())
			Expect(gotResult.GetResultId()).To(Equal("only-prebuilt"))
		})
	})
})

// levelRig runs two analyzers of one DAG level, relationship and requires
// (no dependencies, so the DAG orders the level alphabetically), against a
// collector that holds relationship's collection open until release is
// closed, and records which stages dispatched.
type levelRig struct {
	registry   *analyzer.Registry
	dispatcher *engineTestDispatcher
	collector  *engineTestCollector
	release    chan struct{}
	// failFirst makes relationship's collection fail once released.
	failFirst bool
}

func newLevelRig() *levelRig {
	r := &levelRig{
		registry:   analyzer.NewRegistry(),
		dispatcher: &engineTestDispatcher{},
		release:    make(chan struct{}),
	}
	Expect(analyzer.Register[*emptypb.Empty](r.registry, newStubWithTasks("relationship", makeTasks("relationship", 2)))).To(Succeed())
	Expect(analyzer.Register[*emptypb.Empty](r.registry, newStubWithTasks("requires", makeTasks("requires", 2)))).To(Succeed())
	r.collector = &engineTestCollector{resultsFn: func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
		if req.TaskType == natsbus.TaskRelate {
			<-r.release
			if r.failFirst {
				return nil, errors.New("collection failed")
			}
		}
		results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
		for i, id := range req.ExpectedIDs {
			results[i] = analyzer.TaskResult{TaskID: id, TaskType: string(req.TaskType)}
		}
		return results, nil
	}}
	DeferCleanup(func() {
		select {
		case <-r.release:
		default:
			close(r.release)
		}
	})
	return r
}

// dispatched returns the task types dispatched so far, in order.
func (r *levelRig) dispatched() []natsbus.TaskType {
	r.dispatcher.mu.Lock()
	defer r.dispatcher.mu.Unlock()
	types := make([]natsbus.TaskType, len(r.dispatcher.dispatches))
	for i, d := range r.dispatcher.dispatches {
		types[i] = d.taskType
	}
	return types
}

// execute starts Execute with sequential on or off and returns channels
// delivering its result and error.
func (r *levelRig) execute(ctx context.Context, sequential bool) (<-chan *analysis.ExecutionResult, <-chan error) {
	cfg := validCfg()
	cfg.SequentialStages = sequential
	engine := analysis.New(r.registry, r.dispatcher, r.collector, cfg, allTaskTypes())
	results, errs := make(chan *analysis.ExecutionResult, 1), make(chan error, 1)
	go func() {
		defer GinkgoRecover()
		result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-level", Input: &emptypb.Empty{}})
		results <- result
		errs <- err
	}()
	return results, errs
}

var _ = Describe("Engine stages of one DAG level (analysis.engine.sequential_stages)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx, _ = tenant.WithTenant(context.Background(), "test-tenant")
	})

	It("runs them one after another in the level's order when on, so their tasks are never in flight together", func() {
		rig := newLevelRig()
		results, errs := rig.execute(ctx, true)

		Eventually(rig.dispatched).Should(Equal([]natsbus.TaskType{natsbus.TaskRelate}))
		Consistently(rig.dispatched, 200*time.Millisecond).Should(Equal([]natsbus.TaskType{natsbus.TaskRelate}),
			"requires must not dispatch while relationship's tasks are in flight")
		close(rig.release)

		Eventually(errs).Should(Receive(BeNil()))
		Expect(rig.dispatched()).To(Equal([]natsbus.TaskType{natsbus.TaskRelate, natsbus.TaskRequires}))
		Expect(<-results).To(HaveField("Completed", ConsistOf("relationship", "requires")))
	})

	It("still runs the next stage when the first fails, when on", func() {
		rig := newLevelRig()
		rig.failFirst = true
		results, errs := rig.execute(ctx, true)
		close(rig.release)

		Eventually(errs).Should(Receive(BeNil()))
		result := <-results
		Expect(result.Failed).To(ConsistOf("relationship"))
		Expect(result.Completed).To(ConsistOf("requires"))
		Expect(rig.dispatched()).To(Equal([]natsbus.TaskType{natsbus.TaskRelate, natsbus.TaskRequires}))
	})

	It("skips the level's remaining stages without dispatching them when cancelled during one, when on", func() {
		rig := newLevelRig()
		rig.failFirst = true
		cctx, cancel := context.WithCancel(ctx)
		results, errs := rig.execute(cctx, true)

		Eventually(rig.dispatched).Should(Equal([]natsbus.TaskType{natsbus.TaskRelate}))
		cancel()
		close(rig.release)

		Eventually(errs).Should(Receive(MatchError(context.Canceled)))
		result := <-results
		Expect(result.Skipped).To(ContainElement("requires"))
		Expect(result.Completed).NotTo(ContainElement("requires"))
		Expect(rig.dispatched()).To(Equal([]natsbus.TaskType{natsbus.TaskRelate}))
	})

	It("runs them concurrently when off, so the second dispatches while the first's tasks are in flight", func() {
		rig := newLevelRig()
		results, errs := rig.execute(ctx, false)

		Eventually(rig.dispatched).Should(ConsistOf(natsbus.TaskRelate, natsbus.TaskRequires))
		close(rig.release)

		Eventually(errs).Should(Receive(BeNil()))
		Expect(<-results).To(HaveField("Completed", ConsistOf("relationship", "requires")))
	})
})
