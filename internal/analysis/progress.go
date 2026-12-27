package analysis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/complytime-labs/crosscodex/pkg/telemetry"
)

// ProgressDelta is the change in one stage's task progress since the last
// write. Total is the stage's task count and replaces the stored one. Every
// other count is added to the stored count, except in a Replace delta, which
// replaces the stored row outright (counts and times, not only Total). The
// first write of each run of a stage is a Replace delta, so a stage that runs
// again in the same job (a resume from failure, a restart that resumes the
// job) shows its current run's counts alone, never the sum of two runs. Done is not carried: the store derives it as
// Succeeded+Failed. Succeeded includes CacheHits and other pre-built
// results. LastSuccessAt is the latest worker success in the delta, nil when
// there was none; results served without a worker never set it.
// LastWaitingAt is the latest time the stage was seen waiting: the end of a
// flush interval in which the workers finished tasks that were not the
// stage's and the stage got no result of its own (see stageProgress); nil
// when the delta saw none. Failures breaks Failed down by reason and model:
// its counts are positive and sum to Failed, and it is nil when Failed is 0.
// The store adds it per key like the other counts, and a Replace delta
// replaces it.
type ProgressDelta struct {
	Total, Succeeded, Failed, Retried, CacheHits int
	Replace                                      bool
	LastSuccessAt                                *time.Time
	LastWaitingAt                                *time.Time
	Failures                                     map[FailureKey]int
}

// ProgressStore persists stage progress deltas. The tenant comes from ctx.
// Implementations add each delta to the (tenant, job, stage) row, creating
// it on the first write, and replace the row with a Replace delta. One that
// refuses a delta's failure breakdown as breaking its contract (see
// ProgressDelta) wraps ErrInvalidFailureBreakdown and writes nothing.
type ProgressStore interface {
	AddStageProgress(ctx context.Context, jobID, stageName string, d ProgressDelta) error
}

// ErrInvalidFailureBreakdown marks a ProgressStore's refusal of a delta's
// failure breakdown: a reason outside FailureReason, a model the store
// cannot hold, a count that is not positive, or counts that do not sum to
// Failed. The same delta fails the same way every time, so the stage does
// not keep it for the next write (see stageProgress.flush).
var ErrInvalidFailureBreakdown = errors.New("invalid failure breakdown")

// ProgressObserver receives a collection's task events (CollectRequest.Progress).
// Methods are called from the collector's result handler and retry goroutines,
// so implementations must be safe for concurrent use and must not block.
type ProgressObserver interface {
	// TaskSucceeded reports a task's successful result.
	TaskSucceeded()
	// TaskFailed reports a task's final failure, after any retries: why
	// (a member of the closed FailureReason set) and the model the task was
	// sent to ("" when its payload names none).
	TaskFailed(reason FailureReason, model string)
	// TaskRetried reports one retry attempt of a task.
	TaskRetried()
	// WorkerResult reports a result message from a worker on the
	// collection's result subject, whether or not the collection still
	// expects that task.
	WorkerResult()
	// WorkerTick reports a worker progress tick: a worker in the pool
	// finished a task, the collection's own or any other.
	WorkerTick()
}

// defaultProgressFlushInterval is used when WithProgressStore is given no
// positive interval. It matches the default of
// analysis.engine.progress_flush_interval in pkg/config, which crosscodexd
// passes; only engines built from unvalidated configs reach the fallback.
const defaultProgressFlushInterval = 10 * time.Second

// finalFlushTimeout bounds the end-of-stage write, which runs on a context
// detached from the stage's so a cancelled stage still records its final
// counts. It matches the bound on the pipeline's other final-state writes.
const finalFlushTimeout = 30 * time.Second

// progressMetrics are the stage progress instruments (nil-safe).
type progressMetrics struct {
	flushes       metric.Int64Counter
	flushDuration metric.Float64Histogram
}

func newProgressMetrics(mp metric.MeterProvider) progressMetrics {
	var m progressMetrics
	if mp == nil {
		return m
	}
	meter := mp.Meter("crosscodex")
	m.flushes, _ = meter.Int64Counter("analysis.progress.flushes.total",
		metric.WithDescription("Stage progress writes (attribute outcome: ok or failed)"))
	m.flushDuration, _ = meter.Float64Histogram("analysis.progress.flush.duration_ms",
		metric.WithDescription("Duration of one stage progress write"), metric.WithUnit("ms"))
	return m
}

// stageProgress accumulates one stage's task events in memory and writes
// them to a ProgressStore as deltas: on a ticker while the stage runs and
// once at Finish. A failed write keeps its delta for the next one, so no
// event is lost or counted twice. It implements ProgressObserver.
//
// It also tells when the stage is waiting while the workers run other
// work. Every worker result is followed by one tenant-free tick, so ticks
// beyond the stage's own worker results are tasks that were not the stage's.
// Each flush samples both counts. An interval between two flushes is a wait
// when the stage got no result of its own in it and the excess of ticks over
// results grew in it and is still above its start at the next flush: a tick
// can be handled just before the result it follows, so growth that the next
// sample takes back was the stage's own result on its way. The wait is
// recorded (LastWaitingAt, the interval's end) at that next flush, one
// interval late. The stage learns nothing else about the other work: not its
// tenant, job or count.
type stageProgress struct {
	store    ProgressStore
	jobID    string
	stage    string
	interval time.Duration
	logger   *slog.Logger
	tracer   trace.Tracer
	metrics  progressMetrics

	mu      sync.Mutex
	pending ProgressDelta
	dirty   bool

	// ticks and results count WorkerTick and WorkerResult calls. The
	// samples are what flush saw of them: before is the start of the last
	// interval, after its end (at flushed); only flush uses them.
	ticks, results atomic.Int64
	before, after  waitSample
	flushed        time.Time

	// stop ends the ticker goroutine, which closes done on exit.
	stop       chan struct{}
	done       chan struct{}
	finishOnce sync.Once
}

func newStageProgress(store ProgressStore, jobID, stage string, interval time.Duration,
	logger *slog.Logger, tracer trace.Tracer, m progressMetrics) *stageProgress {
	if interval <= 0 {
		interval = defaultProgressFlushInterval
	}
	return &stageProgress{
		store: store, jobID: jobID, stage: stage, interval: interval,
		logger: logger, tracer: tracer, metrics: m,
	}
}

// Start records the stage's task count and its pre-built results, preBuilt
// of which cacheHits came from the result cache, and starts the ticker. The
// first write replaces the stored row: this run is the stage's current one. The
// pre-built results count as succeeded but not as worker successes, so they
// leave LastSuccessAt unset. Call it once, before any observer event.
func (p *stageProgress) Start(ctx context.Context, total, preBuilt, cacheHits int) {
	p.mu.Lock()
	p.pending.Total = total
	p.pending.Replace = true
	p.pending.Succeeded += preBuilt
	p.pending.CacheHits += cacheHits
	p.dirty = true
	p.mu.Unlock()

	p.stop = make(chan struct{})
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A running stage never fails for its progress record: the
				// delta stays pending for the next write.
				if err := p.flush(ctx); err != nil {
					p.logger.WarnContext(ctx, "could not write stage progress; the stored counts lag until a later write succeeds",
						"analyzer", p.stage, "job_id", p.jobID, "error", err)
				}
			}
		}
	}()
}

func (p *stageProgress) TaskSucceeded() {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending.Succeeded++
	p.pending.LastSuccessAt = &now
	p.dirty = true
}

func (p *stageProgress) TaskFailed(reason FailureReason, model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending.Failed++
	if p.pending.Failures == nil {
		p.pending.Failures = make(map[FailureKey]int)
	}
	p.pending.Failures[FailureKey{Reason: reason, Model: model}]++
	p.dirty = true
}

func (p *stageProgress) TaskRetried() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending.Retried++
	p.dirty = true
}

func (p *stageProgress) WorkerResult() { p.results.Add(1) }

func (p *stageProgress) WorkerTick() { p.ticks.Add(1) }

// waitSample is what one flush saw of a stage's worker results and the
// excess of ticks over them.
type waitSample struct{ results, excess int64 }

// noteWaiting samples the counts and records the last interval as a wait in
// the pending delta when it was one (see stageProgress). Only flush calls it.
func (p *stageProgress) noteWaiting() {
	results := p.results.Load()
	now := waitSample{results: results, excess: p.ticks.Load() - results}
	last := p.flushed
	waited := !last.IsZero() && p.after.results == p.before.results &&
		min(p.after.excess, now.excess) > p.before.excess
	p.before, p.after, p.flushed = p.after, now, time.Now()
	if !waited {
		return
	}
	p.mu.Lock()
	p.pending.LastWaitingAt = &last
	p.dirty = true
	p.mu.Unlock()
}

// Finish stops the ticker and writes what is pending. It returns the final
// write's error, so the caller can mark the stage's record stale; later calls
// do nothing and return nil. The write runs detached from ctx's
// cancellation, bounded by finalFlushTimeout.
func (p *stageProgress) Finish(ctx context.Context) error {
	var err error
	p.finishOnce.Do(func() {
		if p.stop != nil {
			close(p.stop)
			<-p.done
		}
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalFlushTimeout)
		defer cancel()
		err = p.flush(flushCtx)
	})
	return err
}

// flush writes the pending delta, if any. On success the delta is cleared;
// on failure it is kept, merged with events that arrived meanwhile, and the
// error is counted and returned. A failure breakdown the store refuses as
// invalid is dropped instead (see the comment at the write). Only the ticker goroutine and, after
// it has stopped, Finish call flush, so two writes never overlap.
func (p *stageProgress) flush(ctx context.Context) error {
	p.noteWaiting()
	p.mu.Lock()
	if !p.dirty {
		p.mu.Unlock()
		return nil
	}
	d := p.pending
	p.pending = ProgressDelta{Total: d.Total}
	p.dirty = false
	p.mu.Unlock()

	ctx, span := telemetry.StartSpan(p.tracer, ctx, "analysis.progress.flush")
	defer span.End()
	span.SetAttributes(attribute.String("job.id", p.jobID), attribute.String("stage.name", p.stage))
	start := time.Now()
	err := p.store.AddStageProgress(ctx, p.jobID, p.stage, d)
	// A breakdown the store refused as invalid would be refused at every
	// later write too, failing them all and leaving the stage's counts
	// stale. Drop it with the failed count it breaks down (the store keeps
	// tasks_failed equal to the breakdown's sum), say so once, and write the
	// rest of the delta at once.
	if errors.Is(err, ErrInvalidFailureBreakdown) {
		p.logger.ErrorContext(ctx, "the store refused this stage's failure breakdown; it was dropped with its failed count, "+
			"so the stage shows fewer failed tasks than it had and done may stay below total",
			"analyzer", p.stage, "job_id", p.jobID, "failed", d.Failed, "error", err)
		d.Failed, d.Failures = 0, nil
		err = p.store.AddStageProgress(ctx, p.jobID, p.stage, d)
	}
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	if p.metrics.flushes != nil {
		p.metrics.flushes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	if p.metrics.flushDuration != nil {
		p.metrics.flushDuration.Record(ctx, float64(time.Since(start).Milliseconds()))
	}
	if err == nil {
		span.SetStatus(codes.Ok, "")
		return nil
	}

	// Re-queue the failed delta. Accepted limit: the store has no
	// idempotency key, so a write that committed but whose response was lost
	// (e.g. the connection dropped after COMMIT) is re-queued here and its
	// counts are added twice by the next write.
	p.mu.Lock()
	p.pending.Replace = p.pending.Replace || d.Replace
	p.pending.Succeeded += d.Succeeded
	p.pending.Failed += d.Failed
	p.pending.Retried += d.Retried
	p.pending.CacheHits += d.CacheHits
	for k, n := range d.Failures {
		if p.pending.Failures == nil {
			p.pending.Failures = make(map[FailureKey]int, len(d.Failures))
		}
		p.pending.Failures[k] += n
	}
	if p.pending.LastSuccessAt == nil {
		p.pending.LastSuccessAt = d.LastSuccessAt
	}
	if p.pending.LastWaitingAt == nil {
		p.pending.LastWaitingAt = d.LastWaitingAt
	}
	p.dirty = true
	p.mu.Unlock()

	err = fmt.Errorf("analysis: write stage progress of analyzer %q for job %q: %w", p.stage, p.jobID, err)
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	return err
}
