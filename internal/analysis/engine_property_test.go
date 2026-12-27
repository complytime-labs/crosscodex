package analysis_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// drawBackoffInputs draws a retry attempt (0..10) and a base delay of
// minBaseMs..5000 milliseconds.
func drawBackoffInputs(t *rapid.T, minBaseMs int) (int, time.Duration) {
	baseMs := rapid.IntRange(minBaseMs, 5000).Draw(t, "baseMs")
	attempt := rapid.IntRange(0, 10).Draw(t, "attempt")
	return attempt, time.Duration(baseMs) * time.Millisecond
}

var _ = Describe("Property Specifications", Ordered, func() {
	Context("computeBackoff — bounded exponential with jitter", func() {
		It("never exceeds base * 2^attempt * 1.25", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				attempt, base := drawBackoffInputs(t, 100)

				result := analysis.ExportComputeBackoff(attempt, base)

				maxExpected := time.Duration(float64(base) * float64(int(1)<<uint(attempt)) * 1.25)
				if result > maxExpected {
					t.Fatalf("backoff %v exceeded max %v for base=%v attempt=%d", result, maxExpected, base, attempt)
				}
			})
		})

		It("never goes below base * 2^attempt * 0.75", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				attempt, base := drawBackoffInputs(t, 100)

				result := analysis.ExportComputeBackoff(attempt, base)

				minExpected := time.Duration(float64(base) * float64(int(1)<<uint(attempt)) * 0.75)
				if result < minExpected {
					t.Fatalf("backoff %v below min %v for base=%v attempt=%d", result, minExpected, base, attempt)
				}
			})
		})

		It("is always non-negative", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				attempt, base := drawBackoffInputs(t, 0)

				result := analysis.ExportComputeBackoff(attempt, base)
				if result < 0 {
					t.Fatalf("negative backoff %v for base=%v attempt=%d", result, base, attempt)
				}
			})
		})
	})

	Context("orderByModel — dispatch order grouped by model", func() {
		It("is a permutation of the tasks, grouped by model in panel order, stable within a model", func() {
			aliases := []string{"panel-1", "panel-2", "panel-3", "other", ""}
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				panel := rapid.SliceOfNDistinct(rapid.SampledFrom(aliases[:4]), 0, 4, rapid.ID[string]).Draw(t, "panel")
				models := rapid.SliceOfN(rapid.SampledFrom(aliases), 0, 40).Draw(t, "models")
				tasks := make([]analyzer.Task, len(models))
				modelOf := make(map[string]string, len(models))
				for i, m := range models {
					fields := map[string]any{}
					if m != "" {
						fields["model"] = m
					}
					payload, err := structpb.NewStruct(fields)
					if err != nil {
						t.Fatalf("building payload: %v", err)
					}
					id := fmt.Sprintf("t%d", i)
					tasks[i] = analyzer.Task{TaskID: id, Payload: payload}
					modelOf[id] = m
				}
				before := slices.Clone(tasks)

				got := analysis.ExportOrderByModel(tasks, panel)

				if !slices.Equal(taskIDsOf(tasks), taskIDsOf(before)) {
					t.Fatalf("input reordered: %v", taskIDsOf(tasks))
				}
				gotIDs := taskIDsOf(got)
				sortedGot, sortedIn := slices.Sorted(slices.Values(gotIDs)), slices.Sorted(slices.Values(taskIDsOf(tasks)))
				if !slices.Equal(sortedGot, sortedIn) {
					t.Fatalf("not a permutation: got %v from %v", gotIDs, taskIDsOf(tasks))
				}
				// Groups: the sequence of models with consecutive repeats
				// collapsed must name each model once.
				var groups []string
				for i, id := range gotIDs {
					if i == 0 || modelOf[id] != modelOf[gotIDs[i-1]] {
						groups = append(groups, modelOf[id])
					}
				}
				seen := map[string]bool{}
				for _, g := range groups {
					if seen[g] {
						t.Fatalf("model %q dispatched in more than one run: %v", g, groups)
					}
					seen[g] = true
				}
				// Panel aliases come first, in panel order.
				var wantPanel []string
				for _, a := range panel {
					if seen[a] {
						wantPanel = append(wantPanel, a)
					}
				}
				if !slices.Equal(groups[:len(wantPanel)], wantPanel) {
					t.Fatalf("groups %v do not start with the panel's order %v", groups, wantPanel)
				}
				// Models outside the panel follow, in first-seen order.
				var wantRest []string
				for _, m := range models {
					if !slices.Contains(panel, m) && !slices.Contains(wantRest, m) {
						wantRest = append(wantRest, m)
					}
				}
				if !slices.Equal(groups[len(wantPanel):], wantRest) {
					t.Fatalf("groups %v after the panel prefix are not the other models in first-seen order %v", groups, wantRest)
				}
				// Stable: within a model, tasks keep their generated order
				// (IDs t<i> were assigned in generation order).
				last := map[string]int{}
				for _, id := range gotIDs {
					var n int
					if _, err := fmt.Sscanf(id, "t%d", &n); err != nil {
						t.Fatalf("parsing %q: %v", id, err)
					}
					if prev, ok := last[modelOf[id]]; ok && n < prev {
						t.Fatalf("model %q reordered: %v", modelOf[id], gotIDs)
					}
					last[modelOf[id]] = n
				}
			})
		})
	})

	Context("max_truncated_rate — when truncated answers stop a stage", func() {
		It("stops the stage exactly when the truncated share of its tasks is above the rate", func() {
			truncated := fmt.Errorf("task_output_truncated: %w", llmclient.ErrOutputTruncated)
			ctx, err := tenant.WithTenant(context.Background(), "test-tenant")
			if err != nil {
				Fail(err.Error())
			}
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				total := rapid.IntRange(1, 60).Draw(t, "total")
				// At least one task answers, so the stage never fails as "all tasks failed".
				truncatedTasks := rapid.IntRange(0, total-1).Draw(t, "truncated")
				rate := rapid.OneOf(rapid.Float64Range(0, 1),
					rapid.Just(float64(truncatedTasks)/float64(total))).Draw(t, "rate")

				registry := analyzer.NewRegistry()
				if err := analyzer.Register[*emptypb.Empty](registry, newStubWithTasks("classify", makeTasks("classify", total))); err != nil {
					t.Fatalf("register: %v", err)
				}
				collector := &engineTestCollector{resultsFn: func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
					results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
					for i, id := range req.ExpectedIDs {
						results[i] = analyzer.TaskResult{TaskID: id, TaskType: "classify"}
						if i < truncatedTasks {
							results[i].Error = truncated
						}
					}
					return results, nil
				}}
				cfg := validCfg()
				cfg.MaxTruncatedRate = rate
				engine := analysis.New(registry, &engineTestDispatcher{}, collector, cfg, allTaskTypes())
				result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-prop", Input: &emptypb.Empty{}})
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}

				wantStop := float64(truncatedTasks)/float64(total) > rate
				stopped := slices.Contains(result.Failed, "classify")
				if stopped != wantStop {
					t.Fatalf("%d of %d truncated at rate %g: stopped=%v, want %v", truncatedTasks, total, rate, stopped, wantStop)
				}
				if stopped && !errors.Is(result.Errors["classify"], llmclient.ErrOutputTruncated) {
					t.Fatalf("stopped with %v, want llm_output_truncated", result.Errors["classify"])
				}
				if !stopped && !slices.Contains(result.Completed, "classify") {
					t.Fatalf("%d of %d truncated at rate %g: stage neither stopped nor completed", truncatedTasks, total, rate)
				}
			})
		})
	})

	Context("sequential_stages — one stage of a level at a time", func() {
		It("runs a level's stages in its order, each stage's collection ending before the next dispatches, and every stage despite failures", func() {
			ctx, err := tenant.WithTenant(context.Background(), "test-tenant")
			if err != nil {
				Fail(err.Error())
			}
			pool := []string{"alpha", "bravo", "charlie", "delta", "echo"}
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				names := rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 1, len(pool), rapid.ID[string]).Draw(t, "names")
				failing := map[string]bool{}
				for _, n := range names {
					failing[n] = rapid.Bool().Draw(t, "fails "+n)
				}

				registry := analyzer.NewRegistry()
				taskTypes := map[string]natsbus.TaskType{}
				for _, n := range names {
					if err := analyzer.Register[*emptypb.Empty](registry, newStubWithTasks(n, makeTasks(n, 2))); err != nil {
						t.Fatalf("register %s: %v", n, err)
					}
					taskTypes[n] = natsbus.TaskType(n)
				}
				dispatcher := &engineTestDispatcher{}
				var overlap []string
				collector := &engineTestCollector{resultsFn: func(req analysis.CollectRequest) ([]analyzer.TaskResult, error) {
					// This stage's dispatch must be the latest, at the start and the end of its collection.
					for _, when := range []string{"start", "end"} {
						dispatcher.mu.Lock()
						last := dispatcher.dispatches[len(dispatcher.dispatches)-1].taskType
						dispatcher.mu.Unlock()
						if last != req.TaskType {
							overlap = append(overlap, fmt.Sprintf("%s dispatched during %s's collection (%s)", last, req.TaskType, when))
						}
						if when == "start" && failing[string(req.TaskType)] {
							return nil, errors.New("collection failed")
						}
					}
					results := make([]analyzer.TaskResult, len(req.ExpectedIDs))
					for i, id := range req.ExpectedIDs {
						results[i] = analyzer.TaskResult{TaskID: id, TaskType: string(req.TaskType)}
					}
					return results, nil
				}}
				cfg := validCfg()
				cfg.SequentialStages = true
				engine := analysis.New(registry, dispatcher, collector, cfg, taskTypes)
				result, err := engine.Execute(ctx, analysis.ExecutionRequest{JobID: "job-prop", Input: &emptypb.Empty{}})
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}

				if len(overlap) > 0 {
					t.Fatalf("stages overlapped: %v", overlap)
				}
				want := slices.Sorted(slices.Values(names))
				var got []string
				for _, d := range dispatcher.dispatches {
					got = append(got, string(d.taskType))
				}
				if !slices.Equal(got, want) {
					t.Fatalf("dispatch order %v, want the level's order %v", got, want)
				}
				for _, n := range names {
					if failing[n] != slices.Contains(result.Failed, n) || failing[n] == slices.Contains(result.Completed, n) {
						t.Fatalf("%s (fails=%v): failed %v, completed %v", n, failing[n], result.Failed, result.Completed)
					}
				}
			})
		})
	})
})

func taskIDsOf(tasks []analyzer.Task) []string {
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.TaskID
	}
	return ids
}
