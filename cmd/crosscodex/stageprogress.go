package main

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
)

// stageProgressJSON is a stage's task progress in run status --json, named
// as in the StageProgress message; last_success_at and last_waiting_at are ""
// when unset.
type stageProgressJSON struct {
	TasksTotal     int32  `json:"tasks_total"`
	TasksDone      int32  `json:"tasks_done"`
	TasksSucceeded int32  `json:"tasks_succeeded"`
	TasksFailed    int32  `json:"tasks_failed"`
	TasksRetried   int32  `json:"tasks_retried"`
	TasksCacheHits int32  `json:"tasks_cache_hits"`
	LastSuccessAt  string `json:"last_success_at"`
	LastWaitingAt  string `json:"last_waiting_at"`
}

func stageProgressToJSON(p *pb.StageProgress) stageProgressJSON {
	return stageProgressJSON{
		TasksTotal: p.GetTasksTotal(), TasksDone: p.GetTasksDone(), TasksSucceeded: p.GetTasksSucceeded(),
		TasksFailed: p.GetTasksFailed(), TasksRetried: p.GetTasksRetried(), TasksCacheHits: p.GetTasksCacheHits(),
		LastSuccessAt: formatStageTime(p.GetLastSuccessAt()), LastWaitingAt: formatStageTime(p.GetLastWaitingAt()),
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

// writeProgressLines prints the "Task progress:" section, one aligned row
// per stage with progress; nothing when no stage has any. Then, when a stage
// is waiting while the workers run other work (waitingForWorkers), a
// "Waiting for workers:" section with a row for each such stage. Times are
// measured to now; a time after now (a daemon clock ahead of this one) shows
// as 0s ago.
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
