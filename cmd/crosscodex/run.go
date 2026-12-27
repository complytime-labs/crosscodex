package main

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	connectrpc "connectrpc.com/connect"
	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
	"github.com/complytime-labs/crosscodex/internal/pipeline"
	"github.com/complytime-labs/crosscodex/pkg/analyzer/results"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newRunCmd(state *cliState) *cobra.Command {
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Start analysis jobs and monitor progress",
		RunE:  func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}

	runCmd.AddCommand(newRunStartCmd(state))
	runCmd.AddCommand(newRunStatusCmd(state))
	runCmd.AddCommand(newRunCancelCmd(state))
	runCmd.AddCommand(newRunRetryCmd(state))

	return runCmd
}

func newRunStartCmd(state *cliState) *cobra.Command {
	const usage = "crosscodex run start --source <catalog-id> --target <catalog-id> [--bidirectional]"
	examples := []string{
		"crosscodex run start --source 3f2a9c1e --target 7b41d0aa",
		"crosscodex run start --source 3f2a9c1e --target 7b41d0aa --bidirectional",
		"crosscodex run start --source 3f2a9c1e --target 3f2a9c1e",
		"crosscodex run start --source 3f2a9c1e --target 7b41d0aa --tenant acme",
		"crosscodex run start --source 3f2a9c1e --target 7b41d0aa --no-cache",
	}
	cmd := &cobra.Command{
		Use:   "start --source <catalog-id> --target <catalog-id>",
		Short: "Map an imported catalog's controls onto another catalog's",
		Long: `Map the controls of an imported source catalog onto a target catalog.

Queues a full analysis job. The job classifies and embeds the controls of
both catalogs, then pairs each source control with its most similar target
controls (source to target). --bidirectional also pairs each target control
with its most similar source controls, so the pair analyzers' LLM calls scale
with source plus target controls, not source controls alone: mapping a
100-control catalog onto a 1,000-control one costs about 11 times as many.

To analyse within one catalog, pass its ID to both --source and --target.
Within one catalog, controls are paired in both directions already, so
--bidirectional is refused there.

LLM results are reused across your tenant's jobs: a request identical to
one an earlier job sent (same text, prompt, model and settings) is answered
from the cache, so re-running an unchanged analysis costs only one probe
call per model. --no-cache sends every call to the model for a fresh run;
its results are still stored for later jobs. "crosscodex run status" shows
what was reused.

Find catalog IDs with "crosscodex catalog list". Analysis runs in the
crosscodexd daemon; embedded mode refuses it.`,
		Example: exampleBlock(examples),
		// Args runs before the connection is opened, so usage errors need no daemon.
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("'%s' takes no file: import the catalog first with \"crosscodex catalog import <file>\", then pass its ID with --source\n\n  Usage: %s",
					cmd.CommandPath(), usage)
			}
			source, _ := cmd.Flags().GetString("source")
			if source == "" {
				return fmt.Errorf("'%s' requires --source <catalog-id>\n\n  Usage: %s\n\n  Find available values:\n    crosscodex catalog list\n\n  Examples:\n%s",
					cmd.CommandPath(), usage, exampleBlock(examples))
			}
			target, _ := cmd.Flags().GetString("target")
			if target == "" {
				return fmt.Errorf("'%s' requires --target <catalog-id>: the catalog whose controls the source's are mapped onto. "+
					"To analyse within one catalog, pass its ID as the target too: --source %s --target %s\n\n  Usage: %s\n\n  Find available values:\n    crosscodex catalog list\n\n  Examples:\n%s",
					cmd.CommandPath(), source, source, usage, exampleBlock(examples))
			}
			if bidirectional, _ := cmd.Flags().GetBool("bidirectional"); bidirectional && target == source {
				return fmt.Errorf("'%s' cannot combine --bidirectional with --target equal to --source: an analysis within one catalog "+
					"already pairs its controls in both directions. To analyse within the catalog, drop --bidirectional, or pass a different --target\n\n  Usage: %s",
					cmd.CommandPath(), usage)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			source, _ := cmd.Flags().GetString("source")
			target, _ := cmd.Flags().GetString("target")
			bidirectional, _ := cmd.Flags().GetBool("bidirectional")
			noCache, _ := cmd.Flags().GetBool("no-cache")
			tenant, _ := cmd.Flags().GetString("tenant")

			req := &pb.StartAnalysisRequest{SourceCatalogId: source, TargetCatalogId: target, Bidirectional: bidirectional, NoCache: noCache}
			if tenant != "" {
				req.TenantContext = &pb.TenantContext{TenantId: tenant}
			}

			resp, err := state.client.StartAnalysis(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to start analysis: %w", err)
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Analysis started\n")
					fmt.Fprintf(w, "Job ID: %s\n", resp.Msg.GetJobId())
					fmt.Fprintf(w, "Status: %s\n", formatJobStatus(resp.Msg.GetStatus()))
				},
				map[string]string{
					"job_id": resp.Msg.GetJobId(),
					"status": resp.Msg.GetStatus().String(),
				},
			)
		},
	}

	cmd.Flags().String("source", "", "ID of the imported catalog whose controls are mapped (see 'crosscodex catalog list')")
	cmd.Flags().String("target", "", "ID of the imported catalog the source's controls are mapped onto; the source's ID analyses within one catalog")
	cmd.Flags().Bool("bidirectional", false, "also map the target's controls onto the source's (pair LLM calls scale with source plus target controls; refused within one catalog)")
	cmd.Flags().Bool("no-cache", false, "skip result-cache lookups: send every LLM call to the model for a fresh run (results are still stored for later jobs)")
	cmd.Flags().String("tenant", "", "Tenant to act on; must be the tenant your client certificate authenticates (default: that tenant)")

	return cmd
}

func newRunStatusCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status <job-id>",
		Short: "Check the status of an analysis job",
		Long: `Check the status of an analysis job by its job ID.

Shows the job's source and target catalogs (name and version as recorded
when the job was created, ID and control count) and the direction it pairs
their controls in. Lists the analyzers the
job runs: those enabled on the daemon when the job was created. Mappings
come only from the relationship analyzer; a job without it produces none,
and the output says so.

Shows, per analyzer, how many LLM results were reused from earlier jobs and
how many calls were sent to the model, and which model answered each alias.
Only figures a signed cache record vouches for are shown; an analyzer
without one shows as not attested, or in progress while the job runs.

Shows, per stage that has dispatched tasks, its task progress as last
recorded by the daemon:

  stage  status  done/total  ok N  cached N  failed N  retried N  last success 42s ago

total is the tasks the stage dispatched. done is ok plus failed: the tasks
that finished. ok includes the cached tasks, answered from the result cache
instead of the model. retried counts retry attempts, not tasks: a task
retried twice counts 2. last success is the time since a worker last
completed a task (cache hits do not move it), or never. A stage that runs
again in the same job (a retry from failure, a resumed job) shows its
latest run only; done never exceeds total. A stage without
recorded progress (not started, or a job from before progress was recorded)
has no row, and no "progress" object in --json.

A stage with failed tasks is listed under "Failed tasks" with its failures
counted by reason and by the model the task was sent to (the alias in the
daemon's config; "default model" when the task named none):

  requires  2 timeout (model panel-2)

A line per listed stage then says what its failures mean. A stage that
completed with failed tasks built its results from the others, so a
completed job can lack answers: for example requires judged those pairs on
the other votes. A stage that failed or was cancelled produced no results;
the job's Error line says why. Truncated answers (output_truncated) stop
their stage only when more of its tasks truncated than the daemon's
analysis.engine.max_truncated_rate allows. The reason is one of timeout, output_truncated,
rate_limited, invalid_payload, audit_failed, tenant_mismatch, llm_error (the
LLM call failed for another reason, such as a refused connection or an HTTP
error), invalid_result (a worker's result could not be read),
redispatch_failed (a retry could not be sent) or other (any other worker
error; the daemon log has its error_category). In --json this is
progress.failures, a list of {reason, model, count} ordered by count, then
reason, then model, whose counts sum to tasks_failed; [] when none failed.
When the daemon could not read a stage's stored breakdown, the row reads
"N failed; breakdown unavailable (see the daemon log)" and --json has
progress.failures_unavailable true and failures [], which then does not
mean that no task failed.

Jobs running at the same time take turns on the workers. A stage is seen
waiting when, over a progress flush interval, the workers finished only
other work (other jobs, of any user or tenant, or this job's other stages)
and the stage got no result. A running stage with unfinished tasks, seen
waiting since its last success, is listed under "Waiting for workers" with
the time since it was last seen waiting; its tasks start in turn. In --json
this is progress.last_waiting_at, "" when never seen: the stage is waiting
when it is RUNNING, tasks_done is below tasks_total, and last_waiting_at is
later than last_success_at or last_success_at is "". Nothing about the other
work is shown but that it ran.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID := args[0]
			tenant, _ := cmd.Flags().GetString("tenant")

			req := &pb.GetJobRequest{
				JobId:                 jobID,
				IncludeCacheSummaries: true,
			}
			if tenant != "" {
				req.TenantContext = &pb.TenantContext{
					TenantId: tenant,
				}
			}

			resp, err := state.client.GetJob(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to get job status: %w", err)
			}

			job := resp.Msg.GetJob()
			catalogs := readJobCatalogs(cmd.Context(), state.client, job.GetConfig(), tenant)
			// A job that failed before the daemon recorded tenant messages
			// kept its raw error, so it is cleaned like other daemon text.
			var jobErr map[string]any
			if job.GetError() != nil {
				jobErr = map[string]any{"message": intanalyzer.CleanDisplay(job.GetError().GetMessage(), maxJobErrorBytes)}
			}

			// The stages show which analyzers the daemon runs the job with:
			// a disabled analyzer gets none. Mappings come only from the
			// relationship analyzer, so without it the job completes with no
			// mappings, which otherwise looks like success.
			analyzers := []string{}
			for _, stage := range job.GetStages() {
				if pipeline.IsAnalyzerStage(stage.GetStageName()) {
					analyzers = append(analyzers, stage.GetStageName())
				}
			}

			stages := make([]map[string]any, len(job.GetStages()))
			for i, stage := range job.GetStages() {
				stages[i] = map[string]any{
					"name":         stage.GetStageName(),
					"status":       stage.GetStatus().String(),
					"started_at":   formatStageTime(stage.GetStartedAt()),
					"completed_at": formatStageTime(stage.GetCompletedAt()),
				}
				if p := stage.GetProgress(); p != nil {
					stages[i]["progress"] = stageProgressToJSON(p)
				}
			}

			panels := panelsOf(job.GetStages())
			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Job: %s\n", job.GetJobId())
					fmt.Fprintf(w, "Status: %s\n", formatJobStatus(job.GetStatus()))
					if catalogs != nil {
						fmt.Fprintf(w, "Source catalog: %s\n", catalogs.Source.describe())
						fmt.Fprintf(w, "Target catalog: %s\n", catalogs.Target.describe())
						fmt.Fprintf(w, "Direction: %s\n", directionText[catalogs.Direction])
					}
					if job.GetAudit() != nil && job.GetAudit().GetCreatedAt() != nil {
						fmt.Fprintf(w, "Created: %s\n", job.GetAudit().GetCreatedAt().AsTime().Format("2006-01-02 15:04:05"))
					}
					if jobErr != nil {
						fmt.Fprintf(w, "Error: %s\n", jobErr["message"])
					}
					if p := job.GetProgress(); p != nil {
						fmt.Fprintf(w, "Stages: %d of %d completed, %d failed, %d cancelled\n",
							p.GetCompletedSteps(), p.GetTotalSteps(), p.GetFailedSteps(), p.GetCancelledSteps())
					}
					if len(analyzers) == 0 {
						fmt.Fprintf(w, "Analyzers: none\n")
					} else {
						fmt.Fprintf(w, "Analyzers: %s\n", strings.Join(analyzers, ", "))
					}
					if !slices.Contains(analyzers, results.RelationshipAnalyzer) {
						fmt.Fprintf(w, "Note: this job has no relationship analyzer, so it produces no mappings. "+
							"To get mappings, set analysis.relationship.enabled to true on the daemon "+
							"(with analysis.relationship.models and an enabled analysis.candidates.generators entry), "+
							"then start a new job.\n")
					}
					writeProgressLines(w, job.GetStages(), time.Now())
					writePanelLines(w, panels)
					writeCacheLines(w, job.GetCacheSummaries(), state.daemon != nil, len(analyzers))
				},
				map[string]any{
					"job_id":    job.GetJobId(),
					"status":    job.GetStatus().String(),
					"audit":     job.GetAudit(),
					"error":     jobErr,
					"progress":  job.GetProgress(),
					"analyzers": analyzers,
					"stages":    stages,
					"analysis":  catalogs.toJSON(),
					"cache":     cacheToJSON(job.GetCacheSummaries()),
					"panels":    panels,
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "crosscodex run status <job-id>",
		usage: "crosscodex run status <job-id>",
		examples: []string{
			"crosscodex run status abc123",
			"crosscodex run status --tenant acme abc123",
		},
	})

	cmd.Flags().String("tenant", "", "Tenant to act on; must be the tenant your client certificate authenticates (default: that tenant)")

	return cmd
}

func newRunCancelCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "cancel <job-id>",
		Aliases: []string{"stop"},
		Short:   "Cancel a running analysis job",
		Long: `Cancel a running analysis job.

This command prompts for confirmation unless --yes is given. Without a
terminal on stdin (a script or pipe) it refuses instead of prompting; pass
--yes to confirm.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID := args[0]
			yes, _ := cmd.Flags().GetBool("yes")
			tenant, _ := cmd.Flags().GetString("tenant")

			if !yes {
				// Without a terminal nobody can answer the prompt: reading a
				// pipe that never closes would hang, and a piped "y" would
				// let a script confirm on a person's behalf.
				if !stdinIsTerminal(cmd.InOrStdin()) {
					return fmt.Errorf("refusing to cancel job %s without confirmation: stdin is not a terminal, so the prompt cannot be answered; pass --yes to confirm (crosscodex run cancel --yes %s)",
						jobID, jobID)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Cancel job %s? (y/N): ", jobID)
				reader := bufio.NewReader(cmd.InOrStdin())
				response, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("failed to read confirmation: %w", err)
				}
				response = strings.TrimSpace(strings.ToLower(response))
				if response != "y" && response != "yes" {
					fmt.Fprintln(cmd.OutOrStdout(), "Cancelled")
					return nil
				}
			}

			req := &pb.CancelJobRequest{
				JobId: jobID,
			}
			if tenant != "" {
				req.TenantContext = &pb.TenantContext{
					TenantId: tenant,
				}
			}

			_, err := state.client.CancelJob(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to cancel job: %w", err)
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Job %s cancellation requested\n", jobID)
				},
				map[string]string{
					"job_id":    jobID,
					"cancelled": "true",
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "crosscodex run cancel <job-id>",
		usage: "crosscodex run cancel <job-id>",
		examples: []string{
			"crosscodex run cancel abc123",
			"crosscodex run cancel --yes abc123",
		},
	})

	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	cmd.Flags().String("tenant", "", "Tenant to act on; must be the tenant your client certificate authenticates (default: that tenant)")

	return cmd
}

func newRunRetryCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "retry <job-id>",
		Short: "Retry a failed or cancelled analysis job",
		Long: `Retry an analysis job.

With --from-failure, the job resumes in place from its first failed or
cancelled stage, keeping the stages that completed; a job whose stages all
completed (its attestation could not be stored) only finishes. The daemon
refuses a job whose failure a retry cannot fix, such as an attestation that
does not verify, and says to start a new job instead.

Without --from-failure, a new job starts over the same catalog and config,
and its ID is printed.

Neither deletes results: a resumed job re-runs only stages that did not
complete, so it asks for no confirmation.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID := args[0]
			fromFailure, _ := cmd.Flags().GetBool("from-failure")

			resp, err := state.client.RetryJob(cmd.Context(), connectrpc.NewRequest(&pb.RetryJobRequest{
				JobId:            jobID,
				RetryFromFailure: fromFailure,
			}))
			if err != nil {
				return fmt.Errorf("failed to retry job %s: %w", jobID, err)
			}
			newJobID := resp.Msg.GetNewJobId()

			return emit(cmd,
				func(w io.Writer, color bool) {
					if fromFailure {
						fmt.Fprintf(w, "Job %s resumed from its failure\n", newJobID)
					} else {
						fmt.Fprintf(w, "Started job %s, a retry of job %s\n", newJobID, jobID)
					}
					fmt.Fprintf(w, "Follow it with: crosscodex run status %s\n", newJobID)
				},
				map[string]any{
					"job_id":         newJobID,
					"retried_job_id": jobID,
					"from_failure":   fromFailure,
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "the job ID crosscodex run start printed; crosscodex run status <job-id> shows whether it failed",
		usage: "crosscodex run retry [--from-failure] <job-id>",
		examples: []string{
			"crosscodex run retry --from-failure abc123",
			"crosscodex run retry abc123",
		},
	})

	cmd.Flags().Bool("from-failure", false, "Resume the job in place from its first failed or cancelled stage instead of starting a new job")

	return cmd
}

// formatStageTime renders a stage timestamp as RFC 3339 with nanoseconds, or
// "" when the stage has not reached that point.
func formatStageTime(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	return ts.AsTime().Format(time.RFC3339Nano)
}

func formatJobStatus(status pb.JobStatus) string {
	switch status {
	case pb.JobStatus_JOB_STATUS_PENDING:
		return "PENDING"
	case pb.JobStatus_JOB_STATUS_RUNNING:
		return "RUNNING"
	case pb.JobStatus_JOB_STATUS_COMPLETED:
		return "COMPLETED"
	case pb.JobStatus_JOB_STATUS_FAILED:
		return "FAILED"
	case pb.JobStatus_JOB_STATUS_CANCELLED:
		return "CANCELLED"
	default:
		return status.String()
	}
}
