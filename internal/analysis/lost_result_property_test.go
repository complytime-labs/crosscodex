package analysis_test

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("Property Specifications", Ordered, func() {
	Context("collecting results of attempts that arrive late, twice or out of order", func() {
		It("ends each task at most once, and never on an error of an attempt older than the current one", func() {
			okPayload, err := structpb.NewStruct(map[string]any{"result": "ok"})
			if err != nil {
				Fail(err.Error())
			}
			okData, err := proto.Marshal(okPayload)
			if err != nil {
				Fail(err.Error())
			}
			ctx, err := tenant.WithTenant(context.Background(), "test-tenant")
			if err != nil {
				Fail(err.Error())
			}

			rapid.Check(GinkgoT(), func(t *rapid.T) {
				const maxRetries = 2
				ids := []string{"t-0", "t-1", "t-2"}
				tasks := make([]analyzer.Task, len(ids))
				for i, id := range ids {
					tasks[i] = analyzer.Task{TaskID: id, TaskType: "requires", Payload: &structpb.Struct{}}
				}
				bus := &natsbustest.Fake{}
				observer := &recordingObserver{}
				handle, err := analysis.NewNATSCollector(bus).PrepareCollect(ctx, analysis.CollectRequest{
					TaskType: natsbus.TaskRequires, JobID: "job-1", ExpectedIDs: ids, Tasks: tasks,
					Timeout: time.Hour, StageTimeout: time.Hour, SuccessTimeout: time.Hour,
					MaxRetries: maxRetries, Backoff: time.Hour, Dispatcher: &fakeDispatcher{}, Progress: observer,
				})
				if err != nil {
					t.Fatalf("PrepareCollect: %v", err)
				}
				defer func() { _ = handle.ExportRelease() }()
				subject, err := natsbus.ResultSubject("test-tenant", natsbus.TaskRequires, "job-1")
				if err != nil {
					t.Fatalf("ResultSubject: %v", err)
				}

				// The reference model: a task's current attempt rises with
				// each retry; an error of an older attempt is ignored.
				type taskState struct {
					attempt int
					done    bool
				}
				model := map[string]*taskState{}
				for _, id := range ids {
					model[id] = &taskState{}
				}
				var want observedProgress
				deliveries := rapid.IntRange(1, 20).Draw(t, "deliveries")
				for i := range deliveries {
					id := rapid.SampledFrom(ids).Draw(t, fmt.Sprintf("task-%d", i))
					attempt := rapid.IntRange(0, maxRetries).Draw(t, fmt.Sprintf("attempt-%d", i))
					kind := rapid.SampledFrom([]string{"success", "retryable", natsbus.ResultErrorAuditFailed}).Draw(t, fmt.Sprintf("kind-%d", i))

					headers := map[string][]string{"X-Task-Id": {id}, "X-Retry-Count": {strconv.Itoa(attempt)}}
					var data []byte
					switch kind {
					case "success":
						data = okData
					case "retryable":
						headers["X-Error"] = []string{"worker error"}
					default:
						headers["X-Error"] = []string{kind}
					}
					if err := bus.Deliver(&natsbus.Message{Subject: subject, Data: data, Headers: headers}); err != nil {
						t.Fatalf("Deliver: %v", err)
					}

					want.results++
					s := model[id]
					switch {
					case s.done:
					case kind == "success":
						s.done = true
						want.succeeded++
					case attempt < s.attempt:
					case kind == "retryable" && s.attempt < maxRetries:
						s.attempt++
						want.retried++
					default:
						s.done = true
						reason := analysis.FailureAuditFailed
						if kind == "retryable" {
							reason = analysis.FailureOther
						}
						if want.failures == nil {
							want.failures = map[analysis.FailureKey]int{}
						}
						want.failures[analysis.FailureKey{Reason: reason}]++
					}
				}
				if got := observer.snapshot(); !reflect.DeepEqual(got, want) {
					t.Fatalf("observer counted %+v, the model %+v", got, want)
				}
			})
		})
	})
})
