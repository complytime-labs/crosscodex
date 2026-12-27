package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	connectrpc "connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
)

// fakeStartAnalysisClient records StartAnalysis requests; other
// GatewayServiceClient methods panic through the nil embed.
type fakeStartAnalysisClient struct {
	crosscodexv1connect.GatewayServiceClient
	calls []*pb.StartAnalysisRequest
	err   error
}

func (f *fakeStartAnalysisClient) StartAnalysis(_ context.Context, req *connectrpc.Request[pb.StartAnalysisRequest]) (*connectrpc.Response[pb.StartAnalysisResponse], error) {
	f.calls = append(f.calls, req.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connectrpc.NewResponse(&pb.StartAnalysisResponse{JobId: "job-1", Status: pb.JobStatus_JOB_STATUS_PENDING}), nil
}

var _ = Describe("run start", func() {
	var fake *fakeStartAnalysisClient

	newCmd := func() *cobra.Command {
		cmd := newRunCmd(&cliState{client: fake})
		cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
		return cmd
	}

	BeforeEach(func() { fake = &fakeStartAnalysisClient{} })

	It("starts analysis of the named catalog and prints the job", func() {
		out, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-2")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls).To(HaveLen(1))
		Expect(fake.calls[0].GetSourceCatalogId()).To(Equal("cat-1"))
		Expect(fake.calls[0].GetTargetCatalogId()).To(Equal("cat-2"))
		Expect(fake.calls[0].GetBidirectional()).To(BeFalse())
		Expect(fake.calls[0].GetTenantContext()).To(BeNil())
		Expect(out).To(ContainSubstring("Job ID: job-1"))
		Expect(out).To(ContainSubstring("Status: " + formatJobStatus(pb.JobStatus_JOB_STATUS_PENDING)))
	})

	It("passes --tenant as the request's tenant context", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-2", "--tenant", "acme")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls[0].GetTenantContext().GetTenantId()).To(Equal("acme"))
	})

	It("emits job_id and status as JSON", func() {
		out, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-2", "--json")
		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got).To(Equal(map[string]string{"job_id": "job-1", "status": "JOB_STATUS_PENDING"}))
	})

	It("requires --source and says where to find catalog IDs", func() {
		_, _, err := execute(newCmd(), "start")
		Expect(err).To(MatchError(And(ContainSubstring("--source"), ContainSubstring("crosscodex catalog list"))))
		Expect(fake.calls).To(BeEmpty())
	})

	It("refuses a file argument and points at catalog import", func() {
		_, _, err := execute(newCmd(), "start", "nist.json")
		Expect(err).To(MatchError(ContainSubstring("crosscodex catalog import <file>")))
		Expect(fake.calls).To(BeEmpty())
	})

	It("wraps an RPC failure and preserves its code", func() {
		fake.err = connectrpc.NewError(connectrpc.CodeNotFound, errors.New("catalog \"cat-x\" not found"))
		_, _, err := execute(newCmd(), "start", "--source", "cat-x", "--target", "cat-2")
		Expect(err).To(MatchError(And(ContainSubstring("failed to start analysis"), ContainSubstring("not found"))))
		Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeNotFound))
		Expect(fake.calls).To(HaveLen(1))
	})

	It("passes --bidirectional", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-2", "--bidirectional")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls[0].GetBidirectional()).To(BeTrue())
	})

	It("analyses within one catalog when --target equals --source", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls[0].GetSourceCatalogId()).To(Equal("cat-1"))
		Expect(fake.calls[0].GetTargetCatalogId()).To(Equal("cat-1"))
	})

	It("passes --no-cache", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-2", "--no-cache")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls[0].GetNoCache()).To(BeTrue())
	})

	It("leaves the cache on without --no-cache", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-2")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls[0].GetNoCache()).To(BeFalse())
	})

	It("requires --target, says both forms, and never calls the server", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1")
		Expect(err).To(MatchError(SatisfyAll(
			ContainSubstring("requires --target <catalog-id>"),
			ContainSubstring("--source cat-1 --target cat-1"),
			ContainSubstring("crosscodex catalog list"),
		)))
		Expect(fake.calls).To(BeEmpty())
	})

	It("refuses --bidirectional within one catalog and never calls the server", func() {
		_, _, err := execute(newCmd(), "start", "--source", "cat-1", "--target", "cat-1", "--bidirectional")
		Expect(err).To(MatchError(SatisfyAll(
			ContainSubstring("--bidirectional"),
			ContainSubstring("already pairs its controls in both directions"),
			ContainSubstring("drop --bidirectional, or pass a different --target"),
		)))
		Expect(fake.calls).To(BeEmpty())
	})

	It("shows a crosswalk and the within-catalog form in its help", func() {
		out, _, err := execute(newCmd(), "start", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(SatisfyAll(
			ContainSubstring("crosscodex run start --source 3f2a9c1e --target 7b41d0aa"),
			ContainSubstring("crosscodex run start --source 3f2a9c1e --target 3f2a9c1e"),
			ContainSubstring("--bidirectional"),
		))
	})
})

// fakeCancelJobClient records CancelJob requests; other GatewayServiceClient
// methods panic through the nil embed.
type fakeCancelJobClient struct {
	crosscodexv1connect.GatewayServiceClient
	calls []*pb.CancelJobRequest
}

func (f *fakeCancelJobClient) CancelJob(_ context.Context, req *connectrpc.Request[pb.CancelJobRequest]) (*connectrpc.Response[pb.CancelJobResponse], error) {
	f.calls = append(f.calls, req.Msg)
	return connectrpc.NewResponse(&pb.CancelJobResponse{}), nil
}

var _ = Describe("confirming commands", func() {
	var fake *fakeCancelJobClient

	// executeWithStdin runs a run subcommand with stdin as its input and the
	// terminal check answering terminal.
	executeWithStdin := func(stdin string, terminal bool, args ...string) (string, error) {
		original := stdinIsTerminal
		stdinIsTerminal = func(io.Reader) bool { return terminal }
		DeferCleanup(func() { stdinIsTerminal = original })

		cmd := newRunCmd(&cliState{client: fake})
		cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
		cmd.SetIn(strings.NewReader(stdin))
		out, _, err := execute(cmd, args...)
		return out, err
	}

	BeforeEach(func() { fake = &fakeCancelJobClient{} })

	DescribeTable("refuse without --yes when stdin is not a terminal, without prompting or acting",
		func(args []string, action string) {
			// The piped "y" proves the answer is never read: a script cannot
			// confirm on a person's behalf.
			out, err := executeWithStdin("y\n", false, args...)
			Expect(err).To(MatchError(And(
				ContainSubstring("refusing to "+action+" without confirmation"),
				ContainSubstring("stdin is not a terminal"),
				ContainSubstring("pass --yes to confirm"),
			)))
			Expect(out).NotTo(ContainSubstring("(y/N)"))
			Expect(fake.calls).To(BeEmpty())
		},
		Entry("run cancel", []string{"cancel", "job-1"}, "cancel job job-1"),
		Entry("run stop (alias of cancel)", []string{"stop", "job-1"}, "cancel job job-1"),
	)

	DescribeTable("act without prompting when --yes is given, whether or not stdin is a terminal",
		func(args []string, terminal bool) {
			out, err := executeWithStdin("", terminal, args...)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("(y/N)"))
			Expect(fake.calls).To(HaveLen(1))
			Expect(fake.calls[0].GetJobId()).To(Equal("job-1"))
		},
		Entry("run cancel --yes, no terminal", []string{"cancel", "--yes", "job-1"}, false),
		Entry("run cancel -y, terminal", []string{"cancel", "-y", "job-1"}, true),
	)

	DescribeTable("on a terminal, prompt and act only on a yes answer",
		func(answer string, wantCalls int) {
			out, err := executeWithStdin(answer, true, "cancel", "job-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Cancel job job-1? (y/N): "))
			Expect(fake.calls).To(HaveLen(wantCalls))
		},
		Entry("y cancels", "y\n", 1),
		Entry("YES cancels", "YES\n", 1),
		Entry("n does not cancel", "n\n", 0),
		Entry("an empty line does not cancel", "\n", 0),
	)
})

var _ = Describe("stdinIsTerminal", func() {
	DescribeTable("reports no terminal for input a person cannot type into",
		func(in func() io.Reader) {
			Expect(stdinIsTerminal(in())).To(BeFalse())
		},
		Entry("an in-memory reader", func() io.Reader { return strings.NewReader("y\n") }),
		Entry("a regular file", func() io.Reader {
			f, err := os.CreateTemp(GinkgoT().TempDir(), "stdin")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(f.Close)
			return f
		}),
	)
})

// fakeGetJobClient serves GetJob with job (jobErr when set) and GetCatalog
// from catalogs (NotFound for an absent ID, catalogErr for every lookup when
// set),
// recording each catalog lookup; other GatewayServiceClient methods panic
// through the nil embed.
type fakeGetJobClient struct {
	crosscodexv1connect.GatewayServiceClient
	job            *pb.PipelineJob
	jobErr         error
	catalogs       map[string]*pb.Catalog
	catalogErr     error
	catalogLookups []string
	// jobRequests records each GetJob request.
	jobRequests []*pb.GetJobRequest
}

func (f *fakeGetJobClient) GetJob(_ context.Context, req *connectrpc.Request[pb.GetJobRequest]) (*connectrpc.Response[pb.GetJobResponse], error) {
	f.jobRequests = append(f.jobRequests, req.Msg)
	if f.jobErr != nil {
		return nil, f.jobErr
	}
	return connectrpc.NewResponse(&pb.GetJobResponse{Job: f.job}), nil
}

func (f *fakeGetJobClient) GetCatalog(_ context.Context, req *connectrpc.Request[pb.GetCatalogRequest]) (*connectrpc.Response[pb.GetCatalogResponse], error) {
	f.catalogLookups = append(f.catalogLookups, req.Msg.GetCatalogId())
	if f.catalogErr != nil {
		return nil, f.catalogErr
	}
	c, ok := f.catalogs[req.Msg.GetCatalogId()]
	if !ok {
		return nil, connectrpc.NewError(connectrpc.CodeNotFound, errors.New("catalog not found. List catalogs to find a valid catalog_id"))
	}
	return connectrpc.NewResponse(&pb.GetCatalogResponse{Catalog: c}), nil
}

var _ = Describe("run status", func() {
	// jobWithStages is a completed job whose stages are named stageNames.
	jobWithStages := func(stageNames ...string) *pb.PipelineJob {
		job := &pb.PipelineJob{JobId: "job-1", Status: pb.JobStatus_JOB_STATUS_COMPLETED}
		for _, name := range stageNames {
			job.Stages = append(job.Stages, &pb.JobStage{StageName: name, Status: pb.JobStatus_JOB_STATUS_COMPLETED})
		}
		return job
	}
	runStatus := func(job *pb.PipelineJob, args ...string) string {
		cmd := newRunCmd(&cliState{client: &fakeGetJobClient{job: job}})
		cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
		out, _, err := execute(cmd, append([]string{"status", "job-1"}, args...)...)
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	const noMappingsNote = "this job has no relationship analyzer, so it produces no mappings"

	DescribeTable("lists the analyzers the job ran, in stage order",
		func(stageNames []string, want string) {
			Expect(runStatus(jobWithStages(stageNames...))).To(ContainSubstring("Analyzers: " + want + "\n"))
		},
		Entry("pair analyzers", []string{"classify", "embedding", "candidate_generation", "relationship", "requires", "synthesis", "graph"},
			"classify, embedding, relationship, requires"),
		Entry("no pair analyzer", []string{"classify", "embedding", "synthesis", "graph"}, "classify, embedding"),
		Entry("no analyzer", []string{"synthesis", "graph"}, "none"),
	)

	DescribeTable("notes that a job without the relationship analyzer produces no mappings, and how to enable it",
		func(stageNames []string) {
			out := runStatus(jobWithStages(stageNames...))
			Expect(out).To(ContainSubstring(noMappingsNote))
			Expect(out).To(ContainSubstring("set analysis.relationship.enabled"))
			Expect(out).To(ContainSubstring("then start a new job"))
		},
		Entry("only per-control analyzers", []string{"classify", "embedding", "artifacts", "synthesis", "graph"}),
		Entry("requires only: REQUIRES edges are not mappings", []string{"classify", "embedding", "candidate_generation", "requires", "synthesis", "graph"}),
		Entry("no analyzer", []string{"synthesis", "graph"}),
	)

	It("shows how many stages completed, failed and were cancelled", func() {
		job := jobWithStages("classify", "embedding", "synthesis", "graph")
		job.Progress = &pb.JobProgress{TotalSteps: 4, CompletedSteps: 1, FailedSteps: 1, CancelledSteps: 1}
		Expect(runStatus(job)).To(ContainSubstring("Stages: 1 of 4 completed, 1 failed, 1 cancelled\n"))
	})

	It("shows why a failed job failed, in text and in JSON", func() {
		const msg = `job job-1 failed because of an internal error (error class retryable). Retry it with "crosscodex run retry job-1"; ` +
			"if it fails again, give your operator trace ID 0af7651916cd43dd8448eb211c80319c."
		job := jobWithStages("classify", "synthesis", "graph")
		job.Status = pb.JobStatus_JOB_STATUS_FAILED
		job.Error = &pb.Error{Message: msg}
		Expect(runStatus(job)).To(ContainSubstring("Error: " + msg + "\n"))

		var got map[string]any
		Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("error", HaveKeyWithValue("message", msg)))
	})

	// A job that failed before the daemon recorded tenant messages keeps
	// its raw error, which may hold terminal escapes or many lines.
	It("shows a job's error on one line, without control characters and bounded, in text and in JSON", func() {
		job := jobWithStages("classify", "synthesis", "graph")
		job.Status = pb.JobStatus_JOB_STATUS_FAILED
		job.Error = &pb.Error{Message: "stopped\x1b]0;owned\x07\nfake line\r\n" + strings.Repeat("x", 5000)}

		out := runStatus(job)
		Expect(out).NotTo(ContainSubstring("\x1b"))
		Expect(out).NotTo(ContainSubstring("\x07"))
		Expect(out).NotTo(ContainSubstring("\nfake line"))
		var line string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "Error: ") {
				line = l
			}
		}
		Expect(line).To(HavePrefix("Error: stopped"))
		Expect(len(line)).To(BeNumerically("<=", len("Error: ")+2048))

		var got map[string]any
		Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("error", HaveKeyWithValue("message", strings.TrimPrefix(line, "Error: "))))
	})

	It("prints no error line for a job without one", func() {
		Expect(runStatus(jobWithStages("classify", "synthesis", "graph"))).NotTo(ContainSubstring("Error:"))
	})

	It("gives no note when the relationship analyzer ran", func() {
		Expect(runStatus(jobWithStages("classify", "embedding", "candidate_generation", "relationship", "synthesis", "graph"))).
			NotTo(ContainSubstring(noMappingsNote))
	})

	It("adds the analyzers to the JSON output", func() {
		out := runStatus(jobWithStages("classify", "embedding", "synthesis", "graph"), "--json")
		var got map[string]any
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("analyzers", []any{"classify", "embedding"}))
		Expect(got).To(HaveKeyWithValue("job_id", "job-1"))
	})

	It("adds each stage's name, status and timings to the JSON output", func() {
		job := jobWithStages()
		job.Stages = []*pb.JobStage{
			{StageName: "embedding", Status: pb.JobStatus_JOB_STATUS_COMPLETED,
				StartedAt:   timestamppb.New(time.Date(2026, 11, 8, 10, 0, 0, 123456789, time.UTC)),
				CompletedAt: timestamppb.New(time.Date(2026, 11, 8, 10, 0, 5, 0, time.UTC))},
			{StageName: "relationship", Status: pb.JobStatus_JOB_STATUS_RUNNING,
				StartedAt: timestamppb.New(time.Date(2026, 11, 8, 10, 0, 5, 0, time.UTC))},
			{StageName: "synthesis", Status: pb.JobStatus_JOB_STATUS_PENDING},
		}
		var got struct {
			Stages []map[string]any `json:"stages"`
		}
		Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
		Expect(got.Stages).To(Equal([]map[string]any{
			{"name": "embedding", "status": "JOB_STATUS_COMPLETED", "started_at": "2026-11-08T10:00:00.123456789Z", "completed_at": "2026-11-08T10:00:05Z"},
			{"name": "relationship", "status": "JOB_STATUS_RUNNING", "started_at": "2026-11-08T10:00:05Z", "completed_at": ""},
			{"name": "synthesis", "status": "JOB_STATUS_PENDING", "started_at": "", "completed_at": ""},
		}))
	})

	Describe("task progress", func() {
		lastSuccess := time.Date(2026, 11, 24, 9, 30, 0, 0, time.UTC)
		jobWithProgress := func() *pb.PipelineJob {
			job := jobWithStages("classify", "synthesis")
			job.Stages[0].Progress = &pb.StageProgress{TasksTotal: 10, TasksDone: 9, TasksSucceeded: 8, TasksFailed: 1,
				TasksRetried: 3, TasksCacheHits: 2}
			return job
		}

		It("prints a row only for each stage with progress", func() {
			Expect(runStatus(jobWithProgress())).To(ContainSubstring("Task progress:\n" +
				"  classify  COMPLETED  9/10  ok 8  cached 2  failed 1  retried 3  last success never\n"))
		})

		It("prints no task progress section when no stage has progress", func() {
			Expect(runStatus(jobWithStages("classify", "synthesis"))).NotTo(ContainSubstring("Task progress"))
		})

		It("adds a progress object only to the JSON stages with progress", func() {
			job := jobWithProgress()
			job.Stages[0].Progress.LastSuccessAt = timestamppb.New(lastSuccess)
			var got struct {
				Stages []map[string]any `json:"stages"`
			}
			Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
			Expect(got.Stages).To(HaveLen(2))
			Expect(got.Stages[0]).To(HaveKeyWithValue("progress", map[string]any{
				"tasks_total": 10.0, "tasks_done": 9.0, "tasks_succeeded": 8.0, "tasks_failed": 1.0,
				"tasks_retried": 3.0, "tasks_cache_hits": 2.0, "last_success_at": "2026-11-24T09:30:00Z", "last_waiting_at": "",
				"failures": []any{}, "failures_unavailable": false}))
			Expect(got.Stages[1]).NotTo(HaveKey("progress"))
		})

		It("gives an unset last success as an empty JSON string", func() {
			var got struct {
				Stages []map[string]any `json:"stages"`
			}
			Expect(json.Unmarshal([]byte(runStatus(jobWithProgress(), "--json")), &got)).To(Succeed())
			Expect(got.Stages[0]).To(HaveKeyWithValue("progress", HaveKeyWithValue("last_success_at", "")))
		})

		It("states in its help what each count means", func() {
			out, _, err := execute(newRunCmd(&cliState{}), "status", "--help")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("done is ok plus failed"))
			Expect(out).To(ContainSubstring("ok includes the cached tasks"))
			Expect(out).To(ContainSubstring("retried counts retry attempts, not tasks"))
		})

		DescribeTable("writes the rows aligned, with the time since the last success at now",
			func(stages []*pb.JobStage, want string) {
				var buf strings.Builder
				writeProgressLines(&buf, stages, lastSuccess.Add(42*time.Second))
				Expect(buf.String()).To(Equal(want))
			},
			Entry("a stage with a last success and one without",
				[]*pb.JobStage{
					{StageName: "classify", Status: pb.JobStatus_JOB_STATUS_COMPLETED, Progress: &pb.StageProgress{
						TasksTotal: 10, TasksDone: 9, TasksSucceeded: 8, TasksFailed: 1, TasksRetried: 3, TasksCacheHits: 2,
						LastSuccessAt: timestamppb.New(lastSuccess)}},
					{StageName: "synthesis", Status: pb.JobStatus_JOB_STATUS_PENDING},
					{StageName: "relationship", Status: pb.JobStatus_JOB_STATUS_RUNNING, Progress: &pb.StageProgress{TasksTotal: 4}},
				},
				"Task progress:\n"+
					"  classify      COMPLETED  9/10  ok 8  cached 2  failed 1  retried 3  last success 42s ago\n"+
					"  relationship  RUNNING    0/4   ok 0  cached 0  failed 0  retried 0  last success never\n"),
			Entry("a resumed stage whose done exceeds its total, as stored",
				[]*pb.JobStage{{StageName: "requires", Status: pb.JobStatus_JOB_STATUS_RUNNING, Progress: &pb.StageProgress{
					TasksTotal: 4, TasksDone: 6, TasksSucceeded: 6, LastSuccessAt: timestamppb.New(lastSuccess.Add(-90 * time.Second))}}},
				"Task progress:\n  requires  RUNNING  6/4  ok 6  cached 0  failed 0  retried 0  last success 2m12s ago\n"),
			Entry("a last success after now, as from a skewed daemon clock",
				[]*pb.JobStage{{StageName: "requires", Status: pb.JobStatus_JOB_STATUS_RUNNING, Progress: &pb.StageProgress{
					TasksTotal: 1, TasksDone: 1, TasksSucceeded: 1, LastSuccessAt: timestamppb.New(lastSuccess.Add(time.Hour))}}},
				"Task progress:\n  requires  RUNNING  1/1  ok 1  cached 0  failed 0  retried 0  last success 0s ago\n"),
			Entry("a stage name holding a terminal escape and a line break, cleaned",
				[]*pb.JobStage{{StageName: "evil\x1b[2J\nfake", Status: pb.JobStatus_JOB_STATUS_RUNNING, Progress: &pb.StageProgress{}}},
				"Task progress:\n  "+intanalyzer.CleanDisplay("evil\x1b[2J\nfake", maxUntrustedDisplayBytes)+
					"  RUNNING  0/0  ok 0  cached 0  failed 0  retried 0  last success never\n"),
		)

		Describe("failed tasks", func() {
			const failedHeader = "Failed tasks:\n"
			const timeoutPointer = "  For timeouts, see \"Tuning a self-hosted model server\" in deploy/README.md.\n"
			const truncatedPointer = "  For output_truncated, turn the model's reasoning off in the LLM gateway or raise the stage's max_tokens; " +
				"see \"A stage stops: tasks got no answer from the model within their max_tokens budget\" in deploy/README.md.\n"
			stageWith := func(name string, status pb.JobStatus, failures ...*pb.StageFailure) *pb.JobStage {
				var failed int32
				for _, f := range failures {
					failed += f.GetCount()
				}
				return &pb.JobStage{StageName: name, Status: status, Progress: &pb.StageProgress{
					TasksTotal: 150, TasksDone: 150, TasksSucceeded: 150 - failed, TasksFailed: failed, Failures: failures}}
			}
			completed := func(name string, failures ...*pb.StageFailure) *pb.JobStage {
				return stageWith(name, pb.JobStatus_JOB_STATUS_COMPLETED, failures...)
			}
			failedSection := func(stages ...*pb.JobStage) string {
				var buf strings.Builder
				writeProgressLines(&buf, stages, lastSuccess)
				out := buf.String()
				i := strings.Index(out, failedHeader)
				if i < 0 {
					return ""
				}
				return out[i:]
			}

			It("says a completed stage judged the pairs of its timed-out tasks without them, and where timeouts are tuned", func() {
				Expect(failedSection(completed("requires", &pb.StageFailure{Reason: "timeout", Model: "panel-2", Count: 2}))).To(Equal(failedHeader +
					"  requires  2 timeout (model panel-2)\n" +
					"  requires: completed; the pairs of its failed tasks were judged on the other votes, " +
					"or skipped where more than analysis.requires.max_error_rate of a pair's votes failed.\n" +
					timeoutPointer))
			})

			It("says where truncated answers are fixed when a completed stage had some", func() {
				Expect(failedSection(completed("relationship",
					&pb.StageFailure{Reason: "output_truncated", Model: "panel-2", Count: 1},
					&pb.StageFailure{Reason: "timeout", Model: "panel-3", Count: 1}))).To(Equal(failedHeader +
					"  relationship  1 output_truncated (model panel-2), 1 timeout (model panel-3)\n" +
					"  relationship: completed; the pairs of its failed tasks were judged on the other models' votes.\n" +
					timeoutPointer + truncatedPointer))
			})

			It("says a failed stage stopped and produced no results, pointing at the job's error", func() {
				Expect(failedSection(stageWith("relationship", pb.JobStatus_JOB_STATUS_FAILED,
					&pb.StageFailure{Reason: "output_truncated", Model: "panel-2", Count: 1}))).To(Equal(failedHeader +
					"  relationship  1 output_truncated (model panel-2)\n" +
					"  relationship: stopped and produced no results; the job's Error line says why.\n"))
			})

			It("explains each listed stage by its own status and kind, and nothing for stages not listed", func() {
				Expect(failedSection(
					completed("classify", &pb.StageFailure{Reason: "rate_limited", Count: 1}),
					completed("embedding", &pb.StageFailure{Reason: "llm_error", Model: "embed-1", Count: 2}),
					completed("synthesis"),
					stageWith("relationship", pb.JobStatus_JOB_STATUS_FAILED,
						&pb.StageFailure{Reason: "output_truncated", Model: "panel-2", Count: 1},
						&pb.StageFailure{Reason: "timeout", Model: "panel-3", Count: 1}),
					stageWith("critique", pb.JobStatus_JOB_STATUS_CANCELLED, &pb.StageFailure{Reason: "timeout", Model: "panel-1", Count: 1}),
					stageWith("artifacts", pb.JobStatus_JOB_STATUS_RUNNING, &pb.StageFailure{Reason: "other", Model: "panel-1", Count: 3}),
				)).To(Equal(failedHeader +
					"  classify      1 rate_limited (default model)\n" +
					"  embedding     2 llm_error (model embed-1)\n" +
					"  relationship  1 output_truncated (model panel-2), 1 timeout (model panel-3)\n" +
					"  critique      1 timeout (model panel-1)\n" +
					"  artifacts     3 other (model panel-1)\n" +
					"  classify: completed; the controls of its failed tasks were left unclassified.\n" +
					"  embedding: completed; the controls of its failed tasks have no vector from those models.\n" +
					"  relationship: stopped and produced no results; the job's Error line says why.\n" +
					"  critique: cancelled; it produced no results.\n" +
					"  artifacts: still running; the answers of its failed tasks will be missing from its results.\n" +
					timeoutPointer))
			})

			It("gives a completed critique and artifacts stage their own consequence", func() {
				Expect(failedSection(
					completed("critique", &pb.StageFailure{Reason: "other", Model: "panel-1", Count: 1}),
					completed("artifacts", &pb.StageFailure{Reason: "other", Model: "panel-1", Count: 1}),
					completed("relationship", &pb.StageFailure{Reason: "other", Model: "panel-1", Count: 1}),
				)).To(HaveSuffix(
					"  critique: completed; the verdicts of its failed tasks were critiqued on the other votes, " +
						"or left uncritiqued where more than analysis.critique.max_error_rate of the votes failed.\n" +
						"  artifacts: completed; the controls of its failed tasks were judged on the other models' votes.\n" +
						"  relationship: completed; the pairs of its failed tasks were judged on the other models' votes.\n"))
			})

			It("prints no classify or embedding explanation when only requires failed", func() {
				out := failedSection(completed("classify"), completed("requires", &pb.StageFailure{Reason: "other", Model: "panel-2", Count: 2}))
				Expect(out).NotTo(ContainSubstring("classify"))
				Expect(out).NotTo(ContainSubstring("embedding"))
				Expect(out).NotTo(ContainSubstring("For timeouts"))
				Expect(out).NotTo(ContainSubstring("For output_truncated"))
			})

			It("lists a stage whose breakdown is unavailable with its failed count, pointing at the daemon log", func() {
				st := stageWith("requires", pb.JobStatus_JOB_STATUS_COMPLETED)
				st.Progress.TasksFailed, st.Progress.TasksSucceeded, st.Progress.FailuresUnavailable = 2, 148, true
				Expect(failedSection(st)).To(Equal(failedHeader +
					"  requires  2 failed; breakdown unavailable (see the daemon log)\n" +
					"  requires: completed; the pairs of its failed tasks were judged on the other votes, " +
					"or skipped where more than analysis.requires.max_error_rate of a pair's votes failed.\n"))
			})

			It("prints the section after the task progress rows, leaving them unchanged", func() {
				var buf strings.Builder
				writeProgressLines(&buf, []*pb.JobStage{completed("requires", &pb.StageFailure{Reason: "timeout", Model: "panel-2", Count: 2})}, lastSuccess)
				Expect(buf.String()).To(HavePrefix("Task progress:\n" +
					"  requires  COMPLETED  150/150  ok 148  cached 0  failed 2  retried 0  last success never\n" + failedHeader))
			})

			It("omits the section when no stage has failed tasks", func() {
				Expect(failedSection(completed("requires"), &pb.JobStage{StageName: "synthesis"})).To(BeEmpty())
			})

			It("cleans a stage name, a model and a reason holding terminal escapes and line breaks", func() {
				name, model, reason := "evil\x1b[2J\nfake", "panel\x1b[2J\nfake  9 timeout", "time\rout\x1b]0;x\x07"
				clean := func(s string) string { return intanalyzer.CleanDisplay(s, maxUntrustedDisplayBytes) }
				Expect(failedSection(completed(name, &pb.StageFailure{Reason: reason, Model: model, Count: 1}))).
					To(Equal(failedHeader + "  " + clean(name) + "  1 " + clean(reason) + " (model " + clean(model) + ")\n" +
						"  " + clean(name) + ": completed; its results lack the answers of its failed tasks.\n"))
			})

			It("gives the breakdown in --json under the stage's progress, in the order received, and whether it was unavailable", func() {
				job := jobWithStages("requires", "relationship")
				job.Stages[0].Progress = &pb.StageProgress{TasksTotal: 4, TasksDone: 4, TasksSucceeded: 1, TasksFailed: 3,
					Failures: []*pb.StageFailure{{Reason: "timeout", Model: "panel-2", Count: 2}, {Reason: "other", Count: 1}}}
				job.Stages[1].Progress = &pb.StageProgress{TasksTotal: 4, TasksDone: 1, TasksFailed: 1, FailuresUnavailable: true}
				var got struct {
					Stages []map[string]any `json:"stages"`
				}
				Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
				Expect(got.Stages[0]).To(HaveKeyWithValue("progress", And(
					HaveKeyWithValue("failures", []any{
						map[string]any{"reason": "timeout", "model": "panel-2", "count": 2.0},
						map[string]any{"reason": "other", "model": "", "count": 1.0},
					}),
					HaveKeyWithValue("failures_unavailable", false))))
				Expect(got.Stages[1]).To(HaveKeyWithValue("progress", And(
					HaveKeyWithValue("failures", []any{}),
					HaveKeyWithValue("failures_unavailable", true))))
			})

			It("states in its help what the failed tasks section shows", func() {
				out, _, err := execute(newRunCmd(&cliState{}), "status", "--help")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring("Failed tasks"))
				Expect(out).To(ContainSubstring("progress.failures"))
				Expect(out).To(ContainSubstring("failures_unavailable"))
				Expect(out).To(ContainSubstring("redispatch_failed"))
				Expect(out).To(ContainSubstring("llm_error"))
				Expect(out).To(ContainSubstring("produced no results"))
			})
		})

		Describe("waiting for workers", func() {
			now := lastSuccess.Add(42 * time.Second)
			const waitingHeader = "Waiting for workers:\n"

			// waitingStage is a running stage with 6 tasks, done of them
			// finished, whose last success and last wait are the given times.
			waitingStage := func(name string, status pb.JobStatus, done int32, last, other *time.Time) *pb.JobStage {
				p := &pb.StageProgress{TasksTotal: 6, TasksDone: done, TasksSucceeded: done}
				if last != nil {
					p.LastSuccessAt = timestamppb.New(*last)
				}
				if other != nil {
					p.LastWaitingAt = timestamppb.New(*other)
				}
				return &pb.JobStage{StageName: name, Status: status, Progress: p}
			}
			at := func(d time.Duration) *time.Time { t := lastSuccess.Add(d); return &t }

			It("says which running stages wait while the workers run other work, and since when", func() {
				var buf strings.Builder
				writeProgressLines(&buf, []*pb.JobStage{
					waitingStage("classify", pb.JobStatus_JOB_STATUS_RUNNING, 0, nil, at(30*time.Second)),
					waitingStage("embedding", pb.JobStatus_JOB_STATUS_RUNNING, 2, at(0), at(40*time.Second)),
				}, now)

				Expect(buf.String()).To(HaveSuffix(waitingHeader +
					"  classify   6 tasks unfinished, no result while the workers ran other work, last seen 12s ago (other jobs, or this job's other stages); jobs take turns on the workers\n" +
					"  embedding  4 tasks unfinished, no result while the workers ran other work, last seen 2s ago (other jobs, or this job's other stages); jobs take turns on the workers\n"))
			})

			DescribeTable("says nothing of waiting for a stage that is not waiting",
				func(stage *pb.JobStage) {
					var buf strings.Builder
					writeProgressLines(&buf, []*pb.JobStage{stage}, now)
					Expect(buf.String()).To(HavePrefix("Task progress:\n"))
					Expect(buf.String()).NotTo(ContainSubstring("Waiting"))
				},
				Entry("never seen waiting", waitingStage("classify", pb.JobStatus_JOB_STATUS_RUNNING, 0, nil, nil)),
				Entry("a success after the last wait", waitingStage("classify", pb.JobStatus_JOB_STATUS_RUNNING, 2, at(40*time.Second), at(30*time.Second))),
				Entry("every task finished", waitingStage("classify", pb.JobStatus_JOB_STATUS_RUNNING, 6, nil, at(30*time.Second))),
				Entry("a stage no longer running", waitingStage("classify", pb.JobStatus_JOB_STATUS_FAILED, 0, nil, at(30*time.Second))),
			)

			It("gives the last wait in --json as last_waiting_at, empty when unset", func() {
				job := jobWithProgress()
				job.Stages = append(job.Stages, waitingStage("embedding", pb.JobStatus_JOB_STATUS_RUNNING, 0, nil, at(30*time.Second)))
				var got struct {
					Stages []map[string]any `json:"stages"`
				}
				Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
				Expect(got.Stages[0]).To(HaveKeyWithValue("progress", HaveKeyWithValue("last_waiting_at", "")))
				Expect(got.Stages[2]).To(HaveKeyWithValue("progress", HaveKeyWithValue("last_waiting_at", "2026-11-24T09:30:30Z")))
			})

			It("explains in its help when a stage is waiting for workers", func() {
				out, _, err := execute(newRunCmd(&cliState{}), "status", "--help")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring("Waiting for workers"))
				Expect(out).To(ContainSubstring("last_waiting_at"))
			})
		})
	})

	It("gives an empty stages list for a job without stages", func() {
		var got map[string]any
		Expect(json.Unmarshal([]byte(runStatus(jobWithStages(), "--json")), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("stages", BeEmpty()))
	})

	It("prints one result cache line per analyzer, aligned, and the summaries in JSON", func() {
		job := jobWithStages("classify", "embedding", "synthesis", "graph")
		job.CacheSummaries = []*pb.AnalyzerCacheSummary{
			{Analyzer: "classify", Attestation: pb.ResultCacheAttestation_RESULT_CACHE_ATTESTATION_ATTESTED,
				Mode: pb.ResultCacheMode_RESULT_CACHE_MODE_ENABLED, Tasks: 2, Hits: 2,
				Models: []*pb.AnalyzerCacheModel{{Alias: "default", ObservedModel: "qwen2.5:14b"}}},
			{Analyzer: "embedding", Attestation: pb.ResultCacheAttestation_RESULT_CACHE_ATTESTATION_UNATTESTED},
		}
		Expect(runStatus(job)).To(ContainSubstring("Result cache:\n" +
			"  classify   2 of 2 reused, 0 sent to model default → qwen2.5:14b\n" +
			"  embedding  cache use not attested: no signed checkpoint vouches for this stage's records\n"))

		var got map[string]any
		Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("cache", HaveLen(2)))
	})

	It("asks the daemon for the job's cache summaries", func() {
		client := &fakeGetJobClient{job: jobWithStages("classify", "synthesis", "graph")}
		cmd := newRunCmd(&cliState{client: client})
		cmd.PersistentFlags().Bool("json", false, "output as JSON")
		_, _, err := execute(cmd, "status", "job-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(client.jobRequests).To(HaveLen(1))
		Expect(client.jobRequests[0].GetIncludeCacheSummaries()).To(BeTrue())
	})

	It("prints no result cache section for a job without summaries, and an empty JSON list", func() {
		job := jobWithStages("classify", "synthesis", "graph")
		Expect(runStatus(job)).NotTo(ContainSubstring("Result cache"))
		var got map[string]any
		Expect(json.Unmarshal([]byte(runStatus(job, "--json")), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("cache", []any{}))
	})

	It("says in embedded mode that cache use is shown only by the daemon", func() {
		cmd := newRunCmd(&cliState{client: &fakeGetJobClient{job: jobWithStages("classify", "synthesis", "graph")}, daemon: &embeddedDaemon{}})
		cmd.PersistentFlags().Bool("json", false, "output as JSON")
		out, _, err := execute(cmd, "status", "job-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Result cache: shown only when connected to crosscodexd\n"))
	})

	It("reports an empty analyzer list as an empty JSON array", func() {
		out := runStatus(jobWithStages("synthesis", "graph"), "--json")
		var got map[string]any
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("analyzers", []any{}))
	})

	Describe("the job's catalogs", func() {
		catalogs := map[string]*pb.Catalog{
			"cat-src": {CatalogId: "cat-src", Name: "CSF 2.0", Version: "2.0", ControlCount: 185},
			"cat-tgt": {CatalogId: "cat-tgt", Name: "NIST SP 800-53", ControlCount: 1196},
		}
		statusOf := func(client *fakeGetJobClient, args ...string) (string, error) {
			cmd := newRunCmd(&cliState{client: client})
			cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
			out, _, err := execute(cmd, append([]string{"status", "job-1"}, args...)...)
			return out, err
		}
		jobOver := func(cfg *pb.JobConfig) *pb.PipelineJob {
			job := jobWithStages("classify", "synthesis", "graph")
			job.Config = cfg
			return job
		}
		// recorded gives cfg the snapshots CreateJob records: each side's
		// label from catalogs, as they were when the job was created.
		recorded := func(cfg *pb.JobConfig) *pb.JobConfig {
			snap := func(id string) *pb.CatalogSnapshot {
				c := catalogs[id]
				return &pb.CatalogSnapshot{CatalogId: id, Name: c.GetName(), Version: c.GetVersion()}
			}
			target := cfg.GetTargetCatalogId()
			if target == "" {
				target = cfg.GetCatalogId()
			}
			cfg.SourceCatalog, cfg.TargetCatalog = snap(cfg.GetCatalogId()), snap(target)
			return cfg
		}
		const notRecorded = " (current name; not recorded when the job was created)"

		It("shows source and target by name, version and ID, each side's control count, and the direction", func() {
			client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt", Bidirectional: true}))}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(SatisfyAll(
				ContainSubstring("Source catalog: CSF 2.0 (version 2.0, ID cat-src, 185 controls)\n"),
				ContainSubstring("Target catalog: NIST SP 800-53 (version not recorded, ID cat-tgt, 1196 controls)\n"),
				ContainSubstring("Direction: both ways (source to target, and target to source)\n"),
			))
			Expect(client.catalogLookups).To(Equal([]string{"cat-src", "cat-tgt"}))
		})

		It("shows a one-way crosswalk's direction", func() {
			client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"}))}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Direction: source to target\n"))
		})

		DescribeTable("shows a job within one catalog with that catalog on both sides, looked up once",
			func(cfg *pb.JobConfig) {
				client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(cfg)}
				out, err := statusOf(client)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(SatisfyAll(
					ContainSubstring("Source catalog: CSF 2.0 (version 2.0, ID cat-src, 185 controls)\n"),
					ContainSubstring("Target catalog: CSF 2.0 (version 2.0, ID cat-src, 185 controls)\n"),
					ContainSubstring("Direction: within one catalog (its controls paired in both directions)\n"),
				))
				Expect(client.catalogLookups).To(Equal([]string{"cat-src"}))
			},
			Entry("explicit target equal to the source", recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-src"})),
			Entry("a target-less config with snapshots", recorded(&pb.JobConfig{CatalogId: "cat-src"})),
		)

		// A re-import under a new name overwrites the catalog's name but
		// keeps its ID, so the job's own record is what names its catalogs.
		It("shows a renamed catalog under the name and version the job recorded", func() {
			job := jobOver(recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"}))
			renamed := map[string]*pb.Catalog{
				"cat-src": {CatalogId: "cat-src", Name: "CSF 2.0 (renamed)", Version: "2.0.1", ControlCount: 185},
				"cat-tgt": catalogs["cat-tgt"],
			}
			out, err := statusOf(&fakeGetJobClient{catalogs: renamed, job: job})
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Source catalog: CSF 2.0 (version 2.0, ID cat-src, 185 controls)\n"))
			Expect(out).NotTo(ContainSubstring("renamed"))
		})

		It("still names a catalog deleted since the job by the label the job recorded", func() {
			cfg := recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"})
			client := &fakeGetJobClient{catalogs: map[string]*pb.Catalog{"cat-src": catalogs["cat-src"]}, job: jobOver(cfg)}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Target catalog: NIST SP 800-53 (version not recorded, ID cat-tgt, " +
				"not found: deleted or purged, or not visible to your tenant)\n"))
		})

		It("labels a job from before snapshots as showing the catalogs' current names", func() {
			client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"})}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(SatisfyAll(
				ContainSubstring("Source catalog: CSF 2.0 (version 2.0, ID cat-src, 185 controls)"+notRecorded+"\n"),
				ContainSubstring("Target catalog: NIST SP 800-53 (version not recorded, ID cat-tgt, 1196 controls)"+notRecorded+"\n"),
			))
		})

		It("marks a job from before snapshots in the JSON output", func() {
			client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(&pb.JobConfig{CatalogId: "cat-src"})}
			out, err := statusOf(client, "--json")
			Expect(err).NotTo(HaveOccurred())
			var got struct {
				Analysis struct {
					Source map[string]any `json:"source_catalog"`
					Target map[string]any `json:"target_catalog"`
				} `json:"analysis"`
			}
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got.Analysis.Source).To(SatisfyAll(HaveKeyWithValue("name", "CSF 2.0"), HaveKeyWithValue("snapshot", false)))
			Expect(got.Analysis.Target).To(HaveKeyWithValue("snapshot", false))
		})

		Describe("a catalog document version", func() {
			const display = "csf @ Rev 2 (2026-01-02 · 012345)"
			versioned := func() *pb.JobConfig {
				cfg := recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"})
				cfg.SourceCatalog.VersionDisplay, cfg.SourceCatalog.SupersedesCatalogId = display, "cat-old"
				return cfg
			}

			It("shows the version the job recorded beside the name, and leaves an unversioned side unchanged", func() {
				out, err := statusOf(&fakeGetJobClient{catalogs: catalogs, job: jobOver(versioned())})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(SatisfyAll(
					ContainSubstring("Source catalog: CSF 2.0 (version 2.0, document version "+display+", ID cat-src, 185 controls)\n"),
					ContainSubstring("Target catalog: NIST SP 800-53 (version not recorded, ID cat-tgt, 1196 controls)\n"),
				))
			})

			It("adds the version and its lineage to the JSON output only for a versioned side", func() {
				out, err := statusOf(&fakeGetJobClient{catalogs: catalogs, job: jobOver(versioned())}, "--json")
				Expect(err).NotTo(HaveOccurred())
				var got struct {
					Analysis struct {
						Source map[string]any `json:"source_catalog"`
						Target map[string]any `json:"target_catalog"`
					} `json:"analysis"`
				}
				Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
				Expect(got.Analysis.Source).To(SatisfyAll(
					HaveKeyWithValue("version_display", display), HaveKeyWithValue("supersedes_catalog_id", "cat-old")))
				Expect(got.Analysis.Target).NotTo(HaveKey("version_display"))
				Expect(got.Analysis.Target).NotTo(HaveKey("supersedes_catalog_id"))
			})

			It("shows a current version for a job from before snapshots", func() {
				current := map[string]*pb.Catalog{
					"cat-src": {CatalogId: "cat-src", Name: "CSF 2.0", Version: "2.0", ControlCount: 185,
						DocumentSlug: "csf", VersionLabel: "Rev 2",
						Audit:      &pb.AuditMetadata{CreatedAt: timestamppb.New(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))},
						Provenance: &pb.ProvenanceMetadata{LineageMetadata: map[string]string{"content_hash": "0123456789"}}},
					"cat-tgt": catalogs["cat-tgt"],
				}
				out, err := statusOf(&fakeGetJobClient{catalogs: current, job: jobOver(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"})})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring("Source catalog: CSF 2.0 (version 2.0, document version " + display + ", ID cat-src, 185 controls)" + notRecorded + "\n"))
			})

			It("shows a recorded version display as one clean line", func() {
				cfg := versioned()
				cfg.SourceCatalog.VersionDisplay = "csf @ R\x1b[2J\n2 (x)"
				out, err := statusOf(&fakeGetJobClient{catalogs: catalogs, job: jobOver(cfg)})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring("document version csf @ R [2J 2 (x), ID cat-src"))
				Expect(out).NotTo(ContainSubstring("\x1b"))
			})
		})

		It("still shows a job whose catalog is gone, by ID", func() {
			client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-gone"})}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Target catalog: cat-gone (not found: deleted or purged, or not visible to your tenant)\n"))
		})

		It("shows an uploader-controlled name and version as one clean line", func() {
			client := &fakeGetJobClient{job: jobOver(&pb.JobConfig{CatalogId: "cat-evil", TargetCatalogId: "cat-evil",
				SourceCatalog: &pb.CatalogSnapshot{CatalogId: "cat-evil", Name: "Evil\x1b]0;pwned\x07\nCatalog", Version: "1\u202e0"}}),
				catalogs: map[string]*pb.Catalog{"cat-evil": {CatalogId: "cat-evil", Name: "Current", ControlCount: 1}}}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Source catalog: Evil ]0;pwned Catalog (version 10, ID cat-evil, 1 controls)\n"))
			Expect(out).NotTo(ContainSubstring("\x1b"))
		})

		// Jobs created before CreateJob confirmed catalog ownership can name
		// any string as a catalog ID.
		It("shows an unvalidated catalog ID as one clean line, found or not", func() {
			evilID := "cat\x1b[2J\nsrc"
			client := &fakeGetJobClient{job: jobOver(&pb.JobConfig{CatalogId: evilID, TargetCatalogId: "gone\x1b[2J"}),
				catalogs: map[string]*pb.Catalog{evilID: {CatalogId: evilID, Name: "CSF 2.0", Version: "2.0", ControlCount: 1}}}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(SatisfyAll(
				ContainSubstring("Source catalog: CSF 2.0 (version 2.0, ID cat [2J src, 1 controls)"+notRecorded+"\n"),
				ContainSubstring("Target catalog: gone [2J (not found: deleted or purged, or not visible to your tenant)\n"),
			))
			Expect(out).NotTo(ContainSubstring("\x1b"))
		})

		It("still shows the job when a catalog lookup fails, marking each catalog it could not read", func() {
			client := &fakeGetJobClient{catalogErr: connectrpc.NewError(connectrpc.CodeUnavailable, errors.New("catalog backend down\x1b[2J")),
				job: jobOver(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"})}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(SatisfyAll(
				ContainSubstring("Job: job-1\n"),
				ContainSubstring("Status: "),
				ContainSubstring("Source catalog: cat-src (lookup failed: unavailable: catalog backend down [2J)\n"),
				ContainSubstring("Target catalog: cat-tgt (lookup failed: unavailable: catalog backend down [2J)\n"),
				ContainSubstring("Direction: source to target\n"),
			))
			Expect(out).NotTo(ContainSubstring("\x1b"))
			Expect(client.catalogLookups).To(Equal([]string{"cat-src", "cat-tgt"}))
		})

		It("reports a failed catalog lookup in the JSON output", func() {
			client := &fakeGetJobClient{catalogErr: connectrpc.NewError(connectrpc.CodeUnavailable, errors.New("catalog backend down")),
				job: jobOver(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"})}
			out, err := statusOf(client, "--json")
			Expect(err).NotTo(HaveOccurred())
			var got struct {
				Analysis struct {
					Source map[string]any `json:"source_catalog"`
				} `json:"analysis"`
			}
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got.Analysis.Source).To(SatisfyAll(
				HaveKeyWithValue("catalog_id", "cat-src"), HaveKeyWithValue("found", false),
				HaveKeyWithValue("lookup_error", "unavailable: catalog backend down"),
			))
		})

		It("fails when the job itself cannot be read", func() {
			client := &fakeGetJobClient{jobErr: connectrpc.NewError(connectrpc.CodeUnavailable, errors.New("gateway down"))}
			_, err := statusOf(client)
			Expect(err).To(MatchError(SatisfyAll(ContainSubstring("failed to get job status"), ContainSubstring("gateway down"))))
			Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeUnavailable))
			Expect(client.catalogLookups).To(BeEmpty())
		})

		It("adds the catalogs and direction to the JSON output", func() {
			client := &fakeGetJobClient{catalogs: catalogs, job: jobOver(recorded(&pb.JobConfig{CatalogId: "cat-src", TargetCatalogId: "cat-tgt"}))}
			out, err := statusOf(client, "--json")
			Expect(err).NotTo(HaveOccurred())
			var got struct {
				Analysis struct {
					Source    map[string]any `json:"source_catalog"`
					Target    map[string]any `json:"target_catalog"`
					Direction string         `json:"direction"`
				} `json:"analysis"`
			}
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got.Analysis.Direction).To(Equal("source_to_target"))
			Expect(got.Analysis.Source).To(SatisfyAll(
				HaveKeyWithValue("catalog_id", "cat-src"), HaveKeyWithValue("name", "CSF 2.0"),
				HaveKeyWithValue("version", "2.0"), HaveKeyWithValue("control_count", BeNumerically("==", 185)),
				HaveKeyWithValue("found", true), HaveKeyWithValue("snapshot", true),
			))
			Expect(got.Analysis.Target).To(HaveKeyWithValue("catalog_id", "cat-tgt"))
		})

		It("shows no catalogs for a job whose config names none, and looks none up", func() {
			client := &fakeGetJobClient{job: jobWithStages("synthesis", "graph")}
			out, err := statusOf(client)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("catalog:"))
			Expect(client.catalogLookups).To(BeEmpty())
		})
	})
})

// fakeRetryJobClient records RetryJob requests and answers with resp or
// err; other GatewayServiceClient methods panic through the nil embed.
type fakeRetryJobClient struct {
	crosscodexv1connect.GatewayServiceClient
	resp  *pb.RetryJobResponse
	err   error
	calls []*pb.RetryJobRequest
}

func (f *fakeRetryJobClient) RetryJob(_ context.Context, req *connectrpc.Request[pb.RetryJobRequest]) (*connectrpc.Response[pb.RetryJobResponse], error) {
	f.calls = append(f.calls, req.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connectrpc.NewResponse(f.resp), nil
}

var _ = Describe("run retry", func() {
	var fake *fakeRetryJobClient

	run := func(args ...string) (string, error) {
		cmd := newRunCmd(&cliState{client: fake})
		cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
		out, _, err := execute(cmd, append([]string{"retry"}, args...)...)
		return out, err
	}

	It("resumes the job in place from its failure with --from-failure", func() {
		fake = &fakeRetryJobClient{resp: &pb.RetryJobResponse{NewJobId: "job-1"}}
		out, err := run("--from-failure", "job-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls).To(HaveLen(1))
		Expect(fake.calls[0].GetJobId()).To(Equal("job-1"))
		Expect(fake.calls[0].GetRetryFromFailure()).To(BeTrue())
		Expect(out).To(And(ContainSubstring("job-1"), ContainSubstring("resumed from its failure"), ContainSubstring("crosscodex run status job-1")))
	})

	It("starts a new job with the same config without --from-failure, naming it", func() {
		fake = &fakeRetryJobClient{resp: &pb.RetryJobResponse{NewJobId: "job-2"}}
		out, err := run("--json", "job-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.calls[0].GetRetryFromFailure()).To(BeFalse())
		var got map[string]any
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got).To(Equal(map[string]any{"job_id": "job-2", "retried_job_id": "job-1", "from_failure": false}))
	})

	It("reports the daemon's refusal with its reason", func() {
		fake = &fakeRetryJobClient{err: connectrpc.NewError(connectrpc.CodeFailedPrecondition,
			errors.New("cannot retry job job-1 from its failure: its attestation does not verify. Start a new job instead"))}
		_, err := run("--from-failure", "job-1")
		Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeFailedPrecondition))
		Expect(err).To(MatchError(And(ContainSubstring("failed to retry job job-1"), ContainSubstring("Start a new job instead"))))
	})

	It("requires a job ID, retrying nothing", func() {
		fake = &fakeRetryJobClient{}
		_, err := run("--from-failure")
		Expect(err).To(MatchError(ContainSubstring("job-id")))
		Expect(fake.calls).To(BeEmpty())
	})
})
