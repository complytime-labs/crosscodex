package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/analysis"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/analyzer/results"
)

// stageFailureJSON is one entry of a stage's failure breakdown in run status
// --json, named as in the StageFailure message.
type stageFailureJSON struct {
	Reason string `json:"reason"`
	Model  string `json:"model"`
	Count  int32  `json:"count"`
}

// stageProgressJSON is a stage's task progress in run status --json, named
// as in the StageProgress message; last_success_at and last_waiting_at are ""
// when unset, and failures is [] when no task failed or the breakdown is
// unavailable (failures_unavailable).
type stageProgressJSON struct {
	TasksTotal     int32              `json:"tasks_total"`
	TasksDone      int32              `json:"tasks_done"`
	TasksSucceeded int32              `json:"tasks_succeeded"`
	TasksFailed    int32              `json:"tasks_failed"`
	TasksRetried   int32              `json:"tasks_retried"`
	TasksCacheHits int32              `json:"tasks_cache_hits"`
	LastSuccessAt  string             `json:"last_success_at"`
	LastWaitingAt  string             `json:"last_waiting_at"`
	Failures       []stageFailureJSON `json:"failures"`
	// FailuresUnavailable: the daemon could not read the breakdown;
	// failures is then [] although tasks_failed may not be 0.
	FailuresUnavailable bool `json:"failures_unavailable"`
}

func stageProgressToJSON(p *pb.StageProgress) stageProgressJSON {
	failures := make([]stageFailureJSON, 0, len(p.GetFailures()))
	for _, f := range p.GetFailures() {
		failures = append(failures, stageFailureJSON{Reason: f.GetReason(), Model: f.GetModel(), Count: f.GetCount()})
	}
	return stageProgressJSON{
		TasksTotal: p.GetTasksTotal(), TasksDone: p.GetTasksDone(), TasksSucceeded: p.GetTasksSucceeded(),
		TasksFailed: p.GetTasksFailed(), TasksRetried: p.GetTasksRetried(), TasksCacheHits: p.GetTasksCacheHits(),
		LastSuccessAt: formatStageTime(p.GetLastSuccessAt()), LastWaitingAt: formatStageTime(p.GetLastWaitingAt()),
		Failures: failures, FailuresUnavailable: p.GetFailuresUnavailable(),
	}
}

// waitingForWorkers reports whether a stage is waiting while the workers run
// other work: it is running, has unfinished tasks, and was last seen waiting
// (last_waiting_at) after its last success, or it has none.
func waitingForWorkers(st *pb.JobStage) bool {
	p := st.GetProgress()
	if st.GetStatus() != pb.JobStatus_JOB_STATUS_RUNNING || p.GetTasksDone() >= p.GetTasksTotal() || p.GetLastWaitingAt() == nil {
		return false
	}
	return p.GetLastSuccessAt() == nil || p.GetLastWaitingAt().AsTime().After(p.GetLastSuccessAt().AsTime())
}

// writeProgressLines prints up to three sections, each only when it has a
// row: "Task progress:", one aligned row per stage with progress; "Failed
// tasks:" (writeFailedLines); and "Waiting for workers:", a row for each
// stage waiting while the workers run other work (waitingForWorkers). Times
// are measured to now; a time after now (a daemon clock ahead of this one)
// shows as 0s ago.
func writeProgressLines(w io.Writer, stages []*pb.JobStage, now time.Time) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header := false
	for _, st := range stages {
		p := st.GetProgress()
		if p == nil {
			continue
		}
		if !header {
			fmt.Fprintf(w, "Task progress:\n")
			header = true
		}
		last := "never"
		if p.GetLastSuccessAt() != nil {
			last = max(now.Sub(p.GetLastSuccessAt().AsTime()), 0).Round(time.Second).String() + " ago"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%d/%d\tok %d\tcached %d\tfailed %d\tretried %d\tlast success %s\n",
			intanalyzer.CleanDisplay(st.GetStageName(), maxUntrustedDisplayBytes), formatJobStatus(st.GetStatus()),
			p.GetTasksDone(), p.GetTasksTotal(), p.GetTasksSucceeded(), p.GetTasksCacheHits(), p.GetTasksFailed(),
			p.GetTasksRetried(), last)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(w, "Error flushing output: %v\n", err)
	}

	writeFailedLines(w, stages)

	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header = false
	for _, st := range stages {
		if !waitingForWorkers(st) {
			continue
		}
		if !header {
			fmt.Fprintf(w, "Waiting for workers:\n")
			header = true
		}
		p := st.GetProgress()
		fmt.Fprintf(tw, "  %s\t%d tasks unfinished, no result while the workers ran other work, last seen %s "+
			"(other jobs, or this job's other stages); jobs take turns on the workers\n",
			intanalyzer.CleanDisplay(st.GetStageName(), maxUntrustedDisplayBytes),
			p.GetTasksTotal()-p.GetTasksDone(), max(now.Sub(p.GetLastWaitingAt().AsTime()), 0).Round(time.Second).String()+" ago")
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(w, "Error flushing output: %v\n", err)
	}
}

// writeFailedLines prints the "Failed tasks:" section: for each stage with
// a failure breakdown, or whose breakdown the daemon could not read, an
// aligned row of its counts by reason and model in the order received (or
// its failed count, marked unavailable). Then, for each listed stage in
// turn, what its failed tasks mean for its results (failedMeaning), and,
// when a task timed out, where timeouts are tuned, and, when a completed
// stage had truncated answers, how to fix them (a stopped stage's error
// already says so). Nothing when no stage is
// listed. Stage names, reasons and models are daemon text, cleaned for the
// terminal; an empty model is the default one.
func writeFailedLines(w io.Writer, stages []*pb.JobStage) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var listed []*pb.JobStage
	timedOut, truncated := false, false
	for _, st := range stages {
		p := st.GetProgress()
		if len(p.GetFailures()) == 0 && !p.GetFailuresUnavailable() {
			continue
		}
		if len(listed) == 0 {
			fmt.Fprintf(w, "Failed tasks:\n")
		}
		listed = append(listed, st)
		row := fmt.Sprintf("%d failed; breakdown unavailable (see the daemon log)", p.GetTasksFailed())
		if !p.GetFailuresUnavailable() {
			parts := make([]string, len(p.GetFailures()))
			for i, f := range p.GetFailures() {
				model := "default model"
				if f.GetModel() != "" {
					model = "model " + intanalyzer.CleanDisplay(f.GetModel(), maxUntrustedDisplayBytes)
				}
				parts[i] = fmt.Sprintf("%d %s (%s)", f.GetCount(), intanalyzer.CleanDisplay(f.GetReason(), maxUntrustedDisplayBytes), model)
				timedOut = timedOut || f.GetReason() == string(analysis.FailureTimeout)
				truncated = truncated || (f.GetReason() == string(analysis.FailureOutputTruncated) &&
					st.GetStatus() == pb.JobStatus_JOB_STATUS_COMPLETED)
			}
			row = strings.Join(parts, ", ")
		}
		fmt.Fprintf(tw, "  %s\t%s\n", intanalyzer.CleanDisplay(st.GetStageName(), maxUntrustedDisplayBytes), row)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(w, "Error flushing output: %v\n", err)
	}
	for _, st := range listed {
		fmt.Fprintf(w, "  %s: %s.\n", intanalyzer.CleanDisplay(st.GetStageName(), maxUntrustedDisplayBytes), failedMeaning(st))
	}
	if timedOut {
		fmt.Fprintf(w, "  For timeouts, see \"Tuning a self-hosted model server\" in deploy/README.md.\n")
	}
	if truncated {
		fmt.Fprintf(w, "  For output_truncated, turn the model's reasoning off in the LLM gateway or raise the stage's max_tokens; "+
			"see \"A stage stops: tasks got no answer from the model within their max_tokens budget\" in deploy/README.md.\n")
	}
}

// completedFailureMeaning is what failed tasks mean for the results of a
// stage that completed, by analyzer name (the analyzerName of each
// internal/analyzer package). The engine aggregates only the successful
// results of a stage with failed tasks.
var completedFailureMeaning = map[string]string{
	results.RelationshipAnalyzer: "the pairs of its failed tasks were judged on the other models' votes",
	results.RequiresAnalyzer: "the pairs of its failed tasks were judged on the other votes, " +
		"or skipped where more than analysis.requires.max_error_rate of a pair's votes failed",
	results.CritiqueAnalyzer: "the verdicts of its failed tasks were critiqued on the other votes, " +
		"or left uncritiqued where more than analysis.critique.max_error_rate of the votes failed",
	"artifacts": "the controls of its failed tasks were judged on the other models' votes",
	"classify":  "the controls of its failed tasks were left unclassified",
	"embedding": "the controls of its failed tasks have no vector from those models",
}

// failedMeaning says what a listed stage's failed tasks mean for its
// results, from its status: a completed stage aggregated its other tasks;
// a failed or cancelled one produced no results.
func failedMeaning(st *pb.JobStage) string {
	switch st.GetStatus() {
	case pb.JobStatus_JOB_STATUS_COMPLETED:
		if m, ok := completedFailureMeaning[st.GetStageName()]; ok {
			return "completed; " + m
		}
		return "completed; its results lack the answers of its failed tasks"
	case pb.JobStatus_JOB_STATUS_FAILED:
		return "stopped and produced no results; the job's Error line says why"
	case pb.JobStatus_JOB_STATUS_CANCELLED:
		return "cancelled; it produced no results"
	default:
		return "still running; the answers of its failed tasks will be missing from its results"
	}
}
