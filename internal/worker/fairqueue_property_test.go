package worker

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/pkg/natsbus"
)

// fairQueueLane is one (tenant, job) a drawn task belongs to. The zero lane
// stands for tasks whose subject does not parse, which share one lane.
type fairQueueLane struct{ tenant, job string }

// malformedWorkSubject is a work subject natsbus.ParseWorkSubject rejects.
const malformedWorkSubject = "crosscodex.work.x"

// fairQueueTask builds the work message of task seq in lane l.
func fairQueueTask(t *rapid.T, l fairQueueLane, seq int) *natsbus.Message {
	subject := malformedWorkSubject
	if l != (fairQueueLane{}) {
		var err error
		subject, err = natsbus.WorkSubject(l.tenant, natsbus.TaskRelate, l.job)
		if err != nil {
			t.Fatalf("WorkSubject(%+v): %v", l, err)
		}
	}
	return &natsbus.Message{
		Subject:  subject,
		Data:     []byte("payload"),
		Headers:  map[string][]string{headerTaskID: {fmt.Sprintf("%s/%s/%d", l.tenant, l.job, seq)}},
		Metadata: natsbus.MessageMetadata{TenantID: l.tenant},
	}
}

var _ = Describe("Property Specifications", Ordered, func() {
	Context("fairQueue — sharing a worker between tenants and jobs", func() {
		It("hands out every task once, in order within its job, and gives no job more than its turn while another tenant or job waits", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				perTurn := rapid.IntRange(1, 5).Draw(t, "tasks per turn")
				lanes := []fairQueueLane{
					{"tenant-a", "job-1"}, {"tenant-a", "job-2"}, {"tenant-a", "job-3"},
					{"tenant-b", "job-1"}, {"tenant-c", "job-9"}, {},
				}
				q := newFairQueue(1<<30, perTurn, nil)

				// queued mirrors the queue: the task IDs of each lane, oldest first.
				queued := map[fairQueueLane][]string{}
				next := map[fairQueueLane]int{}
				var tenantRun, laneRun int
				var last fairQueueLane
				var trace []string
				// waited counts, per tenant, pops of other tenants since its
				// last pop while it had tasks queued.
				waited := map[string]int{}
				// rivals is, per waiting tenant, the most other tenants that
				// had tasks queued at once during its wait.
				rivals := map[string]int{}

				pop := func() {
					it, ok := q.tryPop()
					if !ok {
						t.Fatalf("tryPop found nothing while the model holds %v", queued)
					}
					var l fairQueueLane
					if it.msg.Subject != malformedWorkSubject {
						parts, err := natsbus.ParseWorkSubject(it.msg.Subject)
						if err != nil {
							t.Fatalf("popped a message with subject %q: %v", it.msg.Subject, err)
						}
						l = fairQueueLane{parts.TenantID, parts.JobID}
					}
					trace = append(trace, "pop "+l.tenant+"/"+l.job)
					id := it.msg.Headers[headerTaskID][0]
					if len(queued[l]) == 0 || queued[l][0] != id {
						t.Fatalf("popped %s from %+v, want the lane's oldest of %v", id, l, queued[l])
					}

					// The tenant's and the job's runs, and whether another
					// tenant, or another job of the same tenant, was waiting.
					otherTenantWaiting, otherJobWaiting := false, false
					for k, ids := range queued {
						if len(ids) == 0 || k == l {
							continue
						}
						if k.tenant != l.tenant {
							otherTenantWaiting = true
						} else {
							otherJobWaiting = true
						}
					}
					// Runs count only pops made while another tenant (job)
					// waited: a turn may have begun before it arrived.
					switch {
					case !otherTenantWaiting:
						tenantRun = 0
					case l.tenant == last.tenant:
						tenantRun++
					default:
						tenantRun = 1
					}
					switch {
					case !otherJobWaiting:
						laneRun = 0
					case l == last:
						laneRun++
					default:
						laneRun = 1
					}
					if tenantRun > perTurn && otherTenantWaiting {
						t.Fatalf("tenant %s got %d tasks in a row (per turn %d) while another tenant waited", l.tenant, tenantRun, perTurn)
					}
					if laneRun > perTurn && otherJobWaiting {
						t.Fatalf("job %+v got %d tasks in a row (per turn %d) while another job of its tenant waited", l, laneRun, perTurn)
					}

					// No tenant with queued tasks waits more than one turn of
					// each other tenant that had tasks queued during its wait.
					tenantsWaiting := map[string]bool{}
					for k, ids := range queued {
						if len(ids) > 0 {
							tenantsWaiting[k.tenant] = true
						}
					}
					for tn := range waited {
						if !tenantsWaiting[tn] {
							delete(waited, tn)
							delete(rivals, tn)
						}
					}
					for tn := range tenantsWaiting {
						if tn == l.tenant {
							waited[tn] = 0
							rivals[tn] = 0
							continue
						}
						waited[tn]++
						rivals[tn] = max(rivals[tn], len(tenantsWaiting)-1)
						if limit := perTurn * rivals[tn]; waited[tn] > limit {
							t.Fatalf("tenant %s waited %d pops with tasks queued, more than %d (one turn of each other tenant); trace %v", tn, waited[tn], limit, trace)
						}
					}

					queued[l] = queued[l][1:]
					last = l
				}

				steps := rapid.IntRange(0, 200).Draw(t, "steps")
				for i := 0; i < steps; i++ {
					if rapid.Bool().Draw(t, "push") {
						l := rapid.SampledFrom(lanes).Draw(t, "lane")
						msg := fairQueueTask(t, l, next[l])
						next[l]++
						if !q.push(context.Background(), msg) {
							t.Fatalf("push refused on an open queue")
						}
						queued[l] = append(queued[l], msg.Headers[headerTaskID][0])
						trace = append(trace, "push "+l.tenant+"/"+l.job)
						continue
					}
					if q.len() == 0 {
						continue
					}
					pop()
				}
				for q.len() > 0 {
					pop()
				}
				for l, ids := range queued {
					if len(ids) > 0 {
						t.Fatalf("lane %+v still holds %v in the model after the queue emptied", l, ids)
					}
				}
				if _, ok := q.tryPop(); ok {
					t.Fatalf("tryPop returned a task from an empty queue")
				}
			})
		})
	})
})
