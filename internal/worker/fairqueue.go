package worker

import (
	"context"
	"slices"
	"sync"

	"github.com/complytime-labs/crosscodex/pkg/natsbus"
)

// queuedTask is a work message the worker has received but not started,
// with the context its subscription delivered it on.
type queuedTask struct {
	ctx  context.Context
	msg  *natsbus.Message
	size int64
}

// jobLane holds one job's queued tasks, oldest first.
type jobLane struct {
	job   string
	tasks []queuedTask
}

// tenantLanes holds one tenant's job lanes in turn order; next is the lane
// whose turn comes next within the tenant.
type tenantLanes struct {
	tenant string
	jobs   []*jobLane
	next   int
}

// fairQueue holds the tasks a worker has received but not yet started and
// decides which starts next when a slot frees (see the package doc, "Sharing
// the Worker Between Jobs"). Tasks wait in one FIFO lane per (tenant, job). Turns
// go to tenants in rotation and, within a tenant, to its jobs in rotation;
// a turn takes up to perTurn consecutive tasks from one lane, so a job that
// arrives behind another's backlog waits for at most one turn of every other
// tenant and job with queued tasks, not for the whole backlog.
//
// The queue holds at most maxBytes of message data (subject, headers and
// payload); push waits while a task would exceed it, except into an empty
// queue, so the NATS client's own pending limits bound what waits beyond it,
// as before the queue existed.
//
// The lane key is the work subject's tenant and job tokens. A message whose
// subject does not parse shares one lane, keyed by empty tokens; the handler
// drops it when it starts.
type fairQueue struct {
	maxBytes int64
	perTurn  int
	// onChange, when non-nil, receives the queue's task count and bytes after
	// every change, under the queue's lock; it must not block.
	onChange func(tasks int, bytes int64)

	mu      sync.Mutex
	tenants []*tenantLanes
	// next is the index in tenants of the tenant whose turn is current or
	// comes next; used counts the tasks taken in the current turn.
	next   int
	used   int
	count  int
	bytes  int64
	closed bool
	// changed is closed and replaced on every push, pop and close, waking
	// every push and pop waiting for room or a task.
	changed chan struct{}
}

func newFairQueue(maxBytes int64, perTurn int, onChange func(tasks int, bytes int64)) *fairQueue {
	return &fairQueue{maxBytes: maxBytes, perTurn: perTurn, onChange: onChange, changed: make(chan struct{})}
}

// messageSize is what a queued message counts against maxBytes.
func messageSize(msg *natsbus.Message) int64 {
	n := len(msg.Subject) + len(msg.Data)
	for k, vs := range msg.Headers {
		n += len(k)
		for _, v := range vs {
			n += len(v)
		}
	}
	return int64(n)
}

// push queues msg in its job's lane, waiting while it would take the queue
// past maxBytes. It returns false, without queueing, once the queue is
// closed.
func (q *fairQueue) push(ctx context.Context, msg *natsbus.Message) bool {
	size := messageSize(msg)
	q.mu.Lock()
	for !q.closed && q.count > 0 && q.bytes+size > q.maxBytes {
		changed := q.changed
		q.mu.Unlock()
		<-changed
		q.mu.Lock()
	}
	defer q.mu.Unlock()
	if q.closed {
		return false
	}

	var tenantID, jobID string
	if parts, err := natsbus.ParseWorkSubject(msg.Subject); err == nil {
		tenantID, jobID = parts.TenantID, parts.JobID
	}
	// A new tenant, or a new job of a tenant, joins its rotation last: just
	// before the one whose turn is current or next, which keeps its turn.
	i := slices.IndexFunc(q.tenants, func(t *tenantLanes) bool { return t.tenant == tenantID })
	if i < 0 {
		i = rotationSlot(&q.next, len(q.tenants))
		q.tenants = slices.Insert(q.tenants, i, &tenantLanes{tenant: tenantID})
	}
	t := q.tenants[i]
	j := slices.IndexFunc(t.jobs, func(l *jobLane) bool { return l.job == jobID })
	if j < 0 {
		j = rotationSlot(&t.next, len(t.jobs))
		t.jobs = slices.Insert(t.jobs, j, &jobLane{job: jobID})
	}
	t.jobs[j].tasks = append(t.jobs[j].tasks, queuedTask{ctx: ctx, msg: msg, size: size})
	q.count++
	q.bytes += size
	q.changedLocked()
	return true
}

// rotationSlot returns the index at which a newcomer joins a rotation of n
// members whose next turn is *next: the slot just before that member, so the
// newcomer's turn comes after every current member's. It moves *next past
// the slot, keeping the turn where it was.
func rotationSlot(next *int, n int) int {
	if n == 0 {
		*next = 1
		return 0
	}
	*next %= n
	slot := *next
	*next++
	return slot
}

// pop waits for a task and returns the one whose turn it is. It returns
// false once the queue is closed.
func (q *fairQueue) pop() (queuedTask, bool) {
	q.mu.Lock()
	for !q.closed && q.count == 0 {
		changed := q.changed
		q.mu.Unlock()
		<-changed
		q.mu.Lock()
	}
	defer q.mu.Unlock()
	if q.closed {
		return queuedTask{}, false
	}
	return q.takeLocked(), true
}

// tryPop returns the task whose turn it is without waiting; false when the
// queue is empty or closed.
func (q *fairQueue) tryPop() (queuedTask, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.count == 0 {
		return queuedTask{}, false
	}
	return q.takeLocked(), true
}

// takeLocked removes the oldest task of the lane whose turn it is and moves
// the turn on when the lane is empty or has used its perTurn tasks. An empty
// lane, and a tenant left without lanes, leave the rotation. The caller holds
// mu and has checked count > 0, so every tenant and lane in the rotation
// holds a task.
func (q *fairQueue) takeLocked() queuedTask {
	q.next %= len(q.tenants)
	t := q.tenants[q.next]
	t.next %= len(t.jobs)
	l := t.jobs[t.next]

	task := l.tasks[0]
	l.tasks[0] = queuedTask{}
	l.tasks = l.tasks[1:]
	q.count--
	q.bytes -= task.size
	q.used++

	switch {
	case len(l.tasks) == 0:
		// Removing the lane makes t.next name the tenant's following lane.
		t.jobs = slices.Delete(t.jobs, t.next, t.next+1)
		q.endTurnLocked(t)
	case q.used >= q.perTurn:
		t.next++
		q.endTurnLocked(t)
	}
	q.changedLocked()
	return task
}

// endTurnLocked gives the turn to the next tenant; t, whose turn ended,
// leaves the rotation when it has no lane left.
func (q *fairQueue) endTurnLocked(t *tenantLanes) {
	q.used = 0
	if len(t.jobs) == 0 {
		// Removing the tenant makes q.next name the following tenant.
		q.tenants = slices.Delete(q.tenants, q.next, q.next+1)
		return
	}
	q.next++
}

// len reports how many tasks are queued.
func (q *fairQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.count
}

// close empties and closes the queue, returning the tasks it held, and wakes
// every waiting push and pop: they return false from now on.
func (q *fairQueue) close() []queuedTask {
	q.mu.Lock()
	defer q.mu.Unlock()
	var left []queuedTask
	for _, t := range q.tenants {
		for _, l := range t.jobs {
			left = append(left, l.tasks...)
		}
	}
	q.tenants = nil
	q.count = 0
	q.bytes = 0
	q.closed = true
	q.changedLocked()
	return left
}

// changedLocked wakes every waiter and reports the new size.
func (q *fairQueue) changedLocked() {
	close(q.changed)
	q.changed = make(chan struct{})
	if q.onChange != nil {
		q.onChange(q.count, q.bytes)
	}
}
