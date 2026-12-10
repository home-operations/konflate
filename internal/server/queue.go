package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/gitclone"
)

// Websocket event types.
const (
	eventTypeStatus  = "status"  // a job changed state (pending/running/ready/error)
	eventTypeRemoved = "removed" // a PR is no longer open and was dropped from the store
)

// diffFunc renders a PR into a diff. It matches engine.Engine.Diff, so the real
// engine plugs in directly and tests pass a fake.
type diffFunc func(ctx context.Context, pr api.PR) (api.DiffResult, error)

// reportFunc is called on each terminal render outcome (ready/error) so the
// server can write a commit status back to the forge. nil = write-back off.
type reportFunc func(pr api.PR, st api.JobStatus, sig *api.Signals, errMsg string)

// sweepFunc classifies a PR's next render as sweeping — one that fans out to a
// large share of the cluster (a Flux distribution/operator bump re-rendering
// every app) rather than the usual one-app change. The server wires
// store.sweeping, which reads the PR's last stored render; nil disables the
// classification and renders are bounded by count alone.
type sweepFunc func(pr api.PR) bool

// queue runs diff jobs with bounded concurrency and per-PR coalescing: while a
// PR is in flight, a second enqueue does not start a duplicate render — it
// records the PR as pending so exactly one more render happens after the
// current one finishes (so a webhook burst collapses to at most one trailing
// re-render). The pending entry holds the latest PR metadata, so the trailing
// render reflects the newest head SHA / title / labels rather than the snapshot
// that was in flight when the burst began. Renders classified as sweeping (see
// sweepFunc) are additionally serialized through a single token, so a batch of
// repo-wide PRs can't stack their peak memory into every worker slot at once.
type queue struct {
	diff      diffFunc
	store     *store
	notify    func(api.Event)
	reconcile func(number int) // called when a render finds the PR's head branch gone
	report    reportFunc       // terminal-outcome write-back hook; nil = off
	sweeping  sweepFunc        // classifies a render as sweeping; nil = off
	metrics   *metrics
	log       *slog.Logger

	ctx        context.Context // cancelled on shutdown; threaded into every diff
	sem        chan struct{}
	sweepToken chan struct{} // capacity 1: at most one sweeping render in flight
	// gate is held shared by every render and exclusively by an interrupted
	// PR's retry (see run). A waiting writer holds back renders that ask after
	// it, so the retry waits only for the renders already in flight.
	gate sync.RWMutex
	wg   sync.WaitGroup

	mu       sync.Mutex
	closing  bool // set by wait() during shutdown; a closing queue accepts no new work
	inflight map[int]struct{}
	pending  map[int]api.PR
}

func newQueue(
	ctx context.Context, diff diffFunc, st *store, notify func(api.Event),
	reconcile func(int), m *metrics, log *slog.Logger, concurrency int,
	sweeping sweepFunc, report reportFunc,
) *queue {
	if concurrency < 1 {
		concurrency = 1
	}
	return &queue{
		diff: diff, store: st, notify: notify, reconcile: reconcile, report: report, sweeping: sweeping, metrics: m, log: log,
		ctx:        ctx,
		sem:        make(chan struct{}, concurrency),
		sweepToken: make(chan struct{}, 1),
		inflight:   map[int]struct{}{},
		pending:    map[int]api.PR{},
	}
}

// enqueue schedules a diff for pr, coalescing with any in-flight job for the
// same PR number. Whatever head it renders, the scheduled render stands in for
// the PR's startup retry (see store.takeStartupRetry): the retry is dropped
// before the PR is in flight, so a list can't also take it and queue one more
// render behind it.
func (q *queue) enqueue(pr api.PR) { q.schedule(pr, true) }

// enqueueIdle schedules a diff for pr unless a render of the PR is already
// queued or running, which covers it, and reports whether it scheduled one.
// Deciding under the queue's lock keeps two callers from both scheduling it.
func (q *queue) enqueueIdle(pr api.PR) bool { return q.schedule(pr, false) }

// schedule is enqueue (coalesce) or enqueueIdle; it reports whether it
// started a run.
func (q *queue) schedule(pr api.PR, coalesce bool) bool {
	q.store.dropStartupRetry(pr.Number)
	// Which PRs reach the queue is decided upstream by the CEL PR filter
	// (config.PRFilterExpr) — forks are excluded by default and only tracked when
	// an operator's expression admits them. So whatever arrives here renders.
	q.mu.Lock()
	if q.closing {
		// Draining for shutdown: accept no new work. Gating wg.Add(1) here, under
		// the same lock wait() uses to set closing, is what keeps an Add from
		// racing wait()'s wg.Wait — a sync.WaitGroup misuse that can panic.
		q.mu.Unlock()
		return false
	}
	if _, ok := q.inflight[pr.Number]; ok {
		if coalesce {
			q.pending[pr.Number] = pr // remember the freshest metadata
		}
		q.mu.Unlock()
		return false
	}
	q.inflight[pr.Number] = struct{}{}
	q.wg.Add(1) // under mu and gated by !closing → never concurrent with wait()'s Wait
	q.setDepthLocked()
	q.mu.Unlock()

	q.store.setStatus(pr, api.JobPending)
	q.emit(pr.Number, api.JobPending, "")

	go q.run(pr)
	return true
}

// renderWithRecover runs the engine, converting a panic into an error for that
// one PR. A diff walks rendered cluster output that can hit edge cases; without
// this, a panic in any worker goroutine would crash the whole server (HTTP
// middleware recovers handlers, but these run off the request goroutine).
func (q *queue) renderWithRecover(pr api.PR) (res api.DiffResult, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("diff render panicked: %v", v)
			q.log.Error("diff render panicked", "pr", pr.Number, "panic", v, "stack", string(debug.Stack()))
		}
	}()
	return q.diff(q.ctx, pr)
}

func (q *queue) run(pr api.PR) {
	defer q.wg.Done()

	// A sweeping render — one whose last render fanned out to a large share of
	// the cluster (see store.sweeping) — additionally holds the queue's single
	// sweep token, so at most one is in flight at a time. Render memory scales
	// with the parents a render runs, not the PR count: a batch of repo-wide
	// Flux bumps stacked into every worker slot has a combined live heap no
	// GOMEMLIMIT pressure can compress and OOMs the pod, while the same renders
	// one at a time fit fine. Routine renders keep the full slot count beside a
	// sweeping render; only an interrupted PR's retry renders alone (see gate).
	//
	// The token is taken BEFORE a worker slot: a sweeping render waiting its turn
	// queues outside the worker pool, leaving every slot to routine renders.
	// Taken the other way round, queued sweeping renders would sit on worker
	// slots while blocked on the token and starve the routine ones.
	//
	// Classification happens once per run: a coalesced trailing re-render (the
	// loop below) keeps whatever tokens were taken here, and a PR that turns
	// sweeping mid-run is reclassified on its next enqueue. A brand-new PR's
	// first render passes as routine — its cost is unknown until rendered once —
	// unless a process exit cut a render of it short (see store.sweeping).
	if q.sweeping != nil && q.sweeping(pr) {
		select {
		case q.sweepToken <- struct{}{}:
		default:
			q.log.Info("sweeping render queued behind another sweeping render", "pr", pr.Number)
			select {
			case q.sweepToken <- struct{}{}:
			case <-q.ctx.Done():
				q.clear(pr.Number)
				return
			}
		}
		defer func() { <-q.sweepToken }()
	}

	// Acquire a worker slot, or bail if we're shutting down before we got one.
	select {
	case q.sem <- struct{}{}:
	case <-q.ctx.Done():
		q.clear(pr.Number)
		return
	}
	defer func() { <-q.sem }()

	for {
		var res api.DiffResult
		var err error
		start := time.Now()
		rendered := false
		releaseGate := func() {}
		if n, otherHead := q.store.interruptions(pr); n >= renderInterruptedMax {
			// Goes through the ordinary failure path below: an earlier diff is
			// kept, otherwise the error is reported.
			err = fmt.Errorf("stopped rendering %.12s after %d interrupted renders (likely out of memory); push a new commit to retry",
				pr.HeadSHA, n)
		} else {
			// A PR one of whose renders a process exit cut short renders alone,
			// decided for each render: if the process dies again, nothing beside
			// it is to blame, and a head that fits on its own isn't stopped for
			// what ran next to it. The gate is held until the outcome is stored.
			if n > 0 || otherHead {
				q.gate.Lock()
				releaseGate = q.gate.Unlock
				q.log.Info("rendering an interrupted PR alone", "pr", pr.Number, "head", pr.HeadSHA, "interrupted", n)
			} else {
				q.gate.RLock()
				releaseGate = q.gate.RUnlock
			}
			q.store.setStatus(pr, api.JobRunning)
			q.emit(pr.Number, api.JobRunning, "")
			q.log.Debug("rendering diff", "pr", pr.Number, "head", pr.HeadSHA)

			// The render stays marked running until its outcome is stored below:
			// storing a large result allocates too, and an exit there counts.
			q.store.startRender(pr)
			rendered = true
			res, err = q.renderWithRecover(pr)
			q.metrics.diffDuration.Observe(time.Since(start).Seconds())
		}

		switch {
		case errors.Is(err, gitclone.ErrHeadRefGone):
			// The head branch vanished mid-flight: the PR was merged or closed and
			// its branch deleted between enqueue and render. Not a failure — keep any
			// diff already rendered and reconcile the PR (→ merged shelf / dropped).
			q.metrics.diffTotal.WithLabelValues("gone").Inc()
			q.log.Info("diff skipped: PR head ref gone (merged/closed mid-render)", "pr", pr.Number)
			if q.reconcile != nil {
				q.reconcile(pr.Number)
			}
		case errors.Is(err, context.Canceled):
			// q.ctx is cancelled only on shutdown, so a cancelled render means we're
			// draining — not a failure, and nothing to surface. Leave the stored diff
			// untouched (it re-renders next startup) and stop: don't run a coalesced
			// pending render whose context is just as dead.
			q.metrics.diffTotal.WithLabelValues("canceled").Inc()
			q.log.Debug("diff render canceled (shutting down)", "pr", pr.Number)
			q.store.finishRender(pr, true)
			releaseGate()
			q.clear(pr.Number)
			return
		case err != nil:
			// A real failure or a timeout (DiffTimeout/fetch deadline). Both are
			// transient as far as the store is concerned: failRender keeps the last
			// good render if there is one. Log a new failure at warn (kept) or error
			// (nothing to keep), but demote an identical repeat to debug — failRender
			// reports whether the message changed — so a chronically-broken PR or a
			// down forge doesn't re-warn on every refresh.
			outcome := "error"
			if errors.Is(err, context.DeadlineExceeded) {
				outcome = "timeout"
			}
			q.metrics.diffTotal.WithLabelValues(outcome).Inc()
			msg := err.Error()
			kept, changed := q.store.failRender(pr.Number, msg)
			detail, level := "diff render failed", slog.LevelError
			if kept {
				detail, level = "diff refresh failed; kept last render", slog.LevelWarn
			}
			if !changed {
				level = slog.LevelDebug // same failure as last time: don't re-warn
			}
			q.log.Log(context.Background(), level, detail, "pr", pr.Number, "outcome", outcome, "error", err)
			if kept {
				q.emit(pr.Number, api.JobReady, "")
			} else {
				q.emit(pr.Number, api.JobError, msg)
				if q.report != nil {
					q.report(pr, api.JobError, nil, msg)
				}
			}
		default:
			q.metrics.diffTotal.WithLabelValues("success").Inc()
			sig := q.store.setResult(pr.Number, res) // also clears the failure-dedup signature
			if sig == nil {
				sig = computeSignals(&res) // PR closed mid-render; nothing stored
			}
			q.log.Info("diff rendered", "pr", pr.Number, "duration", time.Since(start).Round(time.Millisecond),
				"resources", sig.Resources, "blocking", sig.Blocking, "caution", sig.Caution, "images", sig.Images, "failures", sig.Failures)
			q.emit(pr.Number, api.JobReady, "")
			if q.report != nil {
				q.report(pr, api.JobReady, sig, "")
			}
		}
		if rendered {
			q.store.finishRender(pr, false)
		}
		releaseGate()

		q.mu.Lock()
		if next, ok := q.pending[pr.Number]; ok {
			delete(q.pending, pr.Number)
			q.mu.Unlock()
			pr = next // a refresh arrived mid-render; render the newest metadata
			continue
		}
		delete(q.inflight, pr.Number)
		q.setDepthLocked()
		q.mu.Unlock()
		return
	}
}

// inFlight returns the numbers of the PRs being rendered or waiting to, in
// order.
func (q *queue) inFlight() []int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Sorted(maps.Keys(q.inflight))
}

// clear drops a PR from the in-flight set (used when shutdown pre-empts it).
func (q *queue) clear(number int) {
	q.mu.Lock()
	delete(q.inflight, number)
	delete(q.pending, number)
	q.setDepthLocked()
	q.mu.Unlock()
}

// wait stops the queue accepting new work, then blocks until all in-flight jobs
// finish. Setting closing under mu before wg.Wait — paired with enqueue calling
// wg.Add only while holding mu and not closing — guarantees no Add runs
// concurrently with this Wait (a refresh tick or webhook goroutine landing
// mid-drain would otherwise risk Go's "WaitGroup misuse" panic, and any job it
// enqueued would leak past shutdown). Call after the context is cancelled so
// in-flight renders observe it and drain promptly.
func (q *queue) wait() {
	q.mu.Lock()
	q.closing = true
	q.mu.Unlock()
	q.wg.Wait()
}

func (q *queue) emit(number int, status api.JobStatus, errMsg string) {
	if q.notify != nil {
		q.notify(api.Event{Type: eventTypeStatus, Number: number, Status: status, Error: errMsg})
	}
}

func (q *queue) setDepthLocked() { q.metrics.queueDepth.Set(float64(len(q.inflight))) }
