package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/gitclone"
	"github.com/home-operations/konflate/internal/persist"
)

func waitTerminal(t *testing.T, st *store, number int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if env, ok := st.get(number); ok && (env.Status == api.JobReady || env.Status == api.JobError) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("PR %d never reached a terminal status", number)
}

// TestQueue_CoalescesRerun verifies that enqueuing the same PR while it is
// rendering does not start a duplicate render, but does schedule exactly one
// trailing re-render — regardless of how many times it was enqueued.
func TestQueue_CoalescesRerun(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	calls := 0
	started := make(chan struct{}, 10)
	release := make(chan struct{})

	diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		started <- struct{}{}
		<-release // block until the test lets this render finish
		return api.DiffResult{PRNumber: pr.Number}, nil
	}

	st := newStore()
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 2, nil, nil)
	pr := api.PR{Number: 1}
	st.upsertPR(pr, false) // record it first, mirroring the real flow (upsert before enqueue)

	q.enqueue(pr)
	<-started // first render is running

	q.enqueue(pr) // coalesced -> one pending re-render
	q.enqueue(pr) // coalesced again -> still just one pending re-render

	release <- struct{}{} // finish render #1
	<-started             // the single trailing re-render begins
	release <- struct{}{} // finish render #2

	waitTerminal(t, st, 1)

	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 2 {
		t.Fatalf("diff called %d times, want exactly 2 (one render + one coalesced re-render)", got)
	}
}

// TestQueue_CoalesceUsesLatestMetadata verifies that when a refresh is coalesced
// into an in-flight render, the trailing re-render uses the newest PR metadata
// (e.g. a head SHA that advanced mid-render), not the snapshot that was running.
func TestQueue_CoalesceUsesLatestMetadata(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []string // head SHA each render observed, in order
	started := make(chan struct{}, 10)
	release := make(chan struct{})

	diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
		mu.Lock()
		seen = append(seen, pr.HeadSHA)
		mu.Unlock()
		started <- struct{}{}
		<-release
		return api.DiffResult{PRNumber: pr.Number}, nil
	}

	st := newStore()
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 1, nil, nil)

	q.enqueue(api.PR{Number: 1, HeadSHA: "old"})
	<-started // "old" is rendering

	// A new push lands mid-render: enqueue the newer metadata, which coalesces.
	st.upsertPR(api.PR{Number: 1, HeadSHA: "new"}, false)
	q.enqueue(api.PR{Number: 1, HeadSHA: "new"})

	release <- struct{}{} // finish "old"
	<-started             // trailing re-render begins
	release <- struct{}{} // finish it
	waitTerminal(t, st, 1)

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "old" || seen[1] != "new" {
		t.Fatalf("renders saw %v, want [old new]", seen)
	}
	if env, _ := st.get(1); env.PR.HeadSHA != "new" {
		t.Fatalf("store head SHA = %q, want %q", env.PR.HeadSHA, "new")
	}
}

// TestQueue_RecoversRenderPanic verifies a panic in the engine marks that PR
// errored instead of crashing the process (the worker runs in its own
// goroutine, so an unrecovered panic would take the whole server down).
func TestQueue_RecoversRenderPanic(t *testing.T) {
	t.Parallel()
	diff := func(context.Context, api.PR) (api.DiffResult, error) { panic("boom") }
	st := newStore()
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 1, nil, nil)

	st.upsertPR(api.PR{Number: 1}, false)
	q.enqueue(api.PR{Number: 1})
	waitTerminal(t, st, 1)

	if env, _ := st.get(1); env.Status != api.JobError || !strings.Contains(env.Error, "panicked") {
		t.Fatalf("a render panic should mark the PR errored, got status=%q err=%q", env.Status, env.Error)
	}
}

// TestQueue_HeadRefGoneReconcilesNotErrors verifies that when a render fails
// because the PR's head branch is gone (merged/closed mid-flight), the queue
// reconciles the PR instead of marking it errored — and a diff rendered earlier
// (while it was open) is left intact rather than clobbered.
func TestQueue_HeadRefGoneReconcilesNotErrors(t *testing.T) {
	t.Parallel()
	diff := func(context.Context, api.PR) (api.DiffResult, error) {
		return api.DiffResult{}, fmt.Errorf("engine: clone PR #1: %w", gitclone.ErrHeadRefGone)
	}
	reconciled := make(chan int, 1)
	st := newStore()
	st.upsertPR(api.PR{Number: 1}, false)
	st.setResult(1, api.DiffResult{PRNumber: 1}) // a diff from when the PR was open
	q := newQueue(context.Background(), diff, st, nil, func(n int) { reconciled <- n }, newMetrics(), discardLog(), 1, nil, nil)

	q.enqueue(api.PR{Number: 1})

	select {
	case n := <-reconciled:
		if n != 1 {
			t.Fatalf("reconcile called with PR %d, want 1", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a head-gone render never triggered reconcile")
	}

	if env, _ := st.get(1); env.Status == api.JobError {
		t.Fatalf("head-gone render must not mark the PR errored, got status=%q err=%q", env.Status, env.Error)
	} else if env.Diff == nil {
		t.Fatal("head-gone render clobbered the previously rendered diff")
	}
}

// TestQueue_CanceledRenderDoesNotErrorOrClobber verifies that a render that
// returns context.Canceled — which happens when the run context is cancelled on
// shutdown — is treated as a drain, not a failure: the PR is not marked errored
// and a previously rendered diff is left intact.
func TestQueue_CanceledRenderDoesNotErrorOrClobber(t *testing.T) {
	t.Parallel()
	diff := func(context.Context, api.PR) (api.DiffResult, error) {
		return api.DiffResult{}, fmt.Errorf("engine: render PR #1: %w", context.Canceled)
	}
	st := newStore()
	st.upsertPR(api.PR{Number: 1}, false)
	st.setResult(1, api.DiffResult{PRNumber: 1}) // a diff from before shutdown
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 1, nil, nil)

	q.enqueue(api.PR{Number: 1})
	q.wait() // the render goroutine takes the canceled branch and returns

	env, _ := st.get(1)
	if env.Status == api.JobError {
		t.Fatalf("a canceled (shutdown) render must not mark the PR errored, got status=%q", env.Status)
	}
	if env.Diff == nil {
		t.Fatal("a canceled render must not clobber the previously rendered diff")
	}
}

// TestQueue_TimeoutFlowsThroughKeepLast verifies a render that times out
// (context.DeadlineExceeded — the DiffTimeout or the fetch deadline) is treated
// as a transient failure: a prior render is kept (the PR stays ready), and a
// first-ever render that times out is surfaced as an error.
func TestQueue_TimeoutFlowsThroughKeepLast(t *testing.T) {
	t.Parallel()
	diff := func(context.Context, api.PR) (api.DiffResult, error) {
		return api.DiffResult{}, fmt.Errorf("engine: render PR #1: %w", context.DeadlineExceeded)
	}

	t.Run("keeps a prior render", func(t *testing.T) {
		t.Parallel()
		st := newStore()
		st.upsertPR(api.PR{Number: 1}, false)
		st.setResult(1, api.DiffResult{PRNumber: 1})
		q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 1, nil, nil)
		q.enqueue(api.PR{Number: 1})
		q.wait() // the single render goroutine finishes after taking the keep-last branch
		env, _ := st.get(1)
		if env.Status == api.JobError {
			t.Fatalf("a timeout with a prior render must not error it, got status=%q", env.Status)
		}
		if env.Diff == nil {
			t.Fatal("a timeout must keep the previously rendered diff")
		}
		if env.RefreshError == "" {
			t.Fatal("a kept-on-timeout render should flag the failed refresh")
		}
	})

	t.Run("errors with no prior render", func(t *testing.T) {
		t.Parallel()
		st := newStore()
		st.upsertPR(api.PR{Number: 2}, false)
		q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 1, nil, nil)
		q.enqueue(api.PR{Number: 2})
		waitTerminal(t, st, 2)
		if env, _ := st.get(2); env.Status != api.JobError {
			t.Fatalf("a first-render timeout with nothing to keep must error, got status=%q", env.Status)
		}
	})
}

// TestQueue_RunsConcurrently verifies that distinct PRs render in parallel up to
// the concurrency limit: with limit 2, both must start before either finishes
// (otherwise the second <-started would deadlock the test).
func TestQueue_RunsConcurrently(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 10)
	release := make(chan struct{})

	diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
		started <- struct{}{}
		<-release
		return api.DiffResult{PRNumber: pr.Number}, nil
	}

	st := newStore()
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 2, nil, nil)

	st.upsertPR(api.PR{Number: 1}, false) // record before enqueue, as the real flow does
	st.upsertPR(api.PR{Number: 2}, false)
	q.enqueue(api.PR{Number: 1})
	q.enqueue(api.PR{Number: 2})

	<-started // both renders must be running concurrently...
	<-started
	close(release) // ...before we release either

	waitTerminal(t, st, 1)
	waitTerminal(t, st, 2)
}

// TestQueue_InterruptedRenders covers the render ledger from the queue's side:
// a render is marked running while it runs and ends its head's streak, and a
// head whose renders a process exit cut short too often fails without
// rendering, keeping an earlier diff when there is one.
func TestQueue_InterruptedRenders(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		interrupted int
		earlier     bool // the PR has a diff from an earlier head
		wantRenders int
		wantStatus  api.JobStatus
		wantReport  bool // a commit status is written: no diff was kept
	}{
		{"below the limit renders", renderInterruptedMax - 1, false, 1, api.JobReady, true},
		{"at the limit fails without rendering", renderInterruptedMax, false, 0, api.JobError, true},
		{"at the limit keeps an earlier diff", renderInterruptedMax, true, 0, api.JobReady, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newStore()
			var mu sync.Mutex
			renders, markedRunning := 0, true
			diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
				st.rendersMu.Lock()
				running := st.renders[pr.Number].Running
				st.rendersMu.Unlock()
				mu.Lock()
				renders++
				markedRunning = markedRunning && running
				mu.Unlock()
				return api.DiffResult{PRNumber: pr.Number, HeadSHA: pr.HeadSHA}, nil
			}
			var reported []api.JobStatus
			runningAtReport := false
			report := func(_ api.PR, s api.JobStatus, _ *api.Signals, _ string) {
				st.rendersMu.Lock()
				running := st.renders[1].Running
				st.rendersMu.Unlock()
				mu.Lock()
				reported = append(reported, s)
				runningAtReport = running
				mu.Unlock()
			}
			pr := api.PR{Number: 1, HeadSHA: "b"}
			st.upsertPR(pr, false)
			if tc.earlier {
				st.setResult(1, api.DiffResult{PRNumber: 1, HeadSHA: "a"})
			}
			st.renders[1] = persist.RenderMark{HeadSHA: "b", Interrupted: tc.interrupted}
			q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 2, st.sweeping, report)
			q.enqueue(pr)
			q.wait()

			mu.Lock()
			defer mu.Unlock()
			env, _ := st.get(1)
			if renders != tc.wantRenders || env.Status != tc.wantStatus {
				t.Fatalf("renders = %d, status %s, want %d renders and %s", renders, env.Status, tc.wantRenders, tc.wantStatus)
			}
			if !markedRunning {
				t.Error("a render ran without its ledger mark set to running")
			}
			if got := len(reported) == 1 && reported[0] == tc.wantStatus; got != tc.wantReport {
				t.Errorf("reported %v, want a %s report: %v", reported, tc.wantStatus, tc.wantReport)
			}
			// The outcome is stored before it is reported; an exit before then
			// must still count, so the render is still marked running.
			if len(reported) > 0 && runningAtReport != (tc.wantRenders > 0) {
				t.Errorf("marked running when reported = %v, want %v", runningAtReport, tc.wantRenders > 0)
			}
			if tc.interrupted >= renderInterruptedMax && !strings.Contains(env.Error+env.RefreshError, "stopped rendering") {
				t.Errorf("error %q / refresh error %q should say konflate stopped rendering the head", env.Error, env.RefreshError)
			}
			if n, _ := st.interruptions(pr); tc.wantRenders > 0 && n != 0 {
				t.Errorf("a finished render must end the streak; interruptions = %d", n)
			}
		})
	}
}

// TestQueue_CancelledRenderKeepsStreak verifies a render a shutdown cancels is
// not an interruption: it neither adds to the head's streak nor clears it.
func TestQueue_CancelledRenderKeepsStreak(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		interrupted int
		wantMark    bool
	}{
		{"a head with a streak keeps it", 1, true},
		{"a head without one leaves no mark", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			started := make(chan struct{})
			diff := func(ctx context.Context, _ api.PR) (api.DiffResult, error) {
				close(started)
				<-ctx.Done()
				return api.DiffResult{}, fmt.Errorf("engine: render: %w", ctx.Err())
			}
			st := newStore()
			pr := api.PR{Number: 1, HeadSHA: "a"}
			st.upsertPR(pr, false)
			if tc.interrupted > 0 {
				st.renders[1] = persist.RenderMark{HeadSHA: "a", Interrupted: tc.interrupted}
			}
			q := newQueue(ctx, diff, st, nil, nil, newMetrics(), discardLog(), 1, st.sweeping, nil)
			q.enqueue(pr)
			<-started
			cancel()
			q.wait()

			st.rendersMu.Lock()
			mark, ok := st.renders[1]
			st.rendersMu.Unlock()
			if ok != tc.wantMark || mark.Running || mark.Interrupted != tc.interrupted {
				t.Errorf("ledger entry %+v (present %v), want present %v with %d interruptions, not running",
					mark, ok, tc.wantMark, tc.interrupted)
			}
		})
	}
}

// gatedRenders is a diff func whose renders block until released, one release
// per render, reporting each start on started.
type gatedRenders struct {
	started chan int
	release map[int]chan struct{}
}

func newGatedRenders(prs ...int) *gatedRenders {
	g := &gatedRenders{started: make(chan int, 10), release: map[int]chan struct{}{}}
	for _, n := range prs {
		g.release[n] = make(chan struct{})
	}
	return g
}

func (g *gatedRenders) diff(_ context.Context, pr api.PR) (api.DiffResult, error) {
	g.started <- pr.Number
	<-g.release[pr.Number]
	return api.DiffResult{PRNumber: pr.Number, HeadSHA: pr.HeadSHA}, nil
}

// expectStarts fails unless the given renders start, in any order.
func (g *gatedRenders) expectStarts(t *testing.T, want ...int) {
	t.Helper()
	got := map[int]int{}
	for range want {
		select {
		case n := <-g.started:
			got[n]++
		case <-time.After(5 * time.Second):
			t.Fatalf("renders started %v, want %v", got, want)
		}
	}
	for _, n := range want {
		if got[n]--; got[n] < 0 {
			t.Fatalf("render %d started an unexpected number of times; want %v", n, want)
		}
	}
}

// expectNoStart fails if a render starts within a short window.
func (g *gatedRenders) expectNoStart(t *testing.T, why string) {
	t.Helper()
	select {
	case n := <-g.started:
		t.Fatalf("render %d started: %s", n, why)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestQueue_InterruptedRenderRunsAlone verifies a retry of an interrupted PR
// renders with nothing beside it: it waits for the routine render in flight,
// and a routine render enqueued meanwhile waits for it, although free worker
// slots remain. A PR whose other head was interrupted renders alone too.
func TestQueue_InterruptedRenderRunsAlone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mark persist.RenderMark
	}{
		{"an interrupted head", persist.RenderMark{HeadSHA: "a", Interrupted: 1}},
		{"another interrupted head of the PR", persist.RenderMark{HeadSHA: "old", Interrupted: renderInterruptedMax}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newGatedRenders(1, 2, 3)
			st := newStore()
			for n := range g.release {
				st.upsertPR(api.PR{Number: n, HeadSHA: "a"}, false)
			}
			st.renders[1] = tc.mark
			q := newQueue(context.Background(), g.diff, st, nil, nil, newMetrics(), discardLog(), 3, st.sweeping, nil)

			q.enqueue(api.PR{Number: 2, HeadSHA: "a"}) // routine
			g.expectStarts(t, 2)
			q.enqueue(api.PR{Number: 1, HeadSHA: "a"}) // the interrupted retry
			g.expectNoStart(t, "the retry must wait for the routine render in flight")
			g.release[2] <- struct{}{}
			g.expectStarts(t, 1)
			q.enqueue(api.PR{Number: 3, HeadSHA: "a"}) // routine, enqueued during the retry
			g.expectNoStart(t, "a routine render must wait for the retry")
			g.release[1] <- struct{}{}
			g.expectStarts(t, 3)
			g.release[3] <- struct{}{}
			q.wait()
		})
	}
}

// TestQueue_StoppedHeadDoesNotWait verifies a head the queue stopped rendering
// fails at once: it renders nothing, so it neither waits for the renders in
// flight nor holds up the next ones.
func TestQueue_StoppedHeadDoesNotWait(t *testing.T) {
	t.Parallel()
	g := newGatedRenders(2)
	st := newStore()
	st.upsertPR(api.PR{Number: 1, HeadSHA: "a"}, false)
	st.upsertPR(api.PR{Number: 2, HeadSHA: "a"}, false)
	st.renders[1] = persist.RenderMark{HeadSHA: "a", Interrupted: renderInterruptedMax}
	q := newQueue(context.Background(), g.diff, st, nil, nil, newMetrics(), discardLog(), 2, st.sweeping, nil)

	q.enqueue(api.PR{Number: 2, HeadSHA: "a"}) // routine, in flight
	g.expectStarts(t, 2)
	q.enqueue(api.PR{Number: 1, HeadSHA: "a"})
	waitTerminal(t, st, 1) // fails while PR 2 still renders
	if env, _ := st.get(1); env.Status != api.JobError {
		t.Errorf("stopped head status = %s, want error", env.Status)
	}
	g.release[2] <- struct{}{}
	q.wait()
}

// TestQueue_TrailingRenderAfterRetryIsRoutine verifies a re-render coalesced
// into an interrupted PR's run renders beside others once the retry has
// finished: the retry ended the head's streak.
func TestQueue_TrailingRenderAfterRetryIsRoutine(t *testing.T) {
	t.Parallel()
	g := newGatedRenders(1, 2)
	st := newStore()
	st.upsertPR(api.PR{Number: 1, HeadSHA: "a"}, false)
	st.upsertPR(api.PR{Number: 2, HeadSHA: "a"}, false)
	st.renders[1] = persist.RenderMark{HeadSHA: "a", Interrupted: 1}
	q := newQueue(context.Background(), g.diff, st, nil, nil, newMetrics(), discardLog(), 2, st.sweeping, nil)

	q.enqueue(api.PR{Number: 1, HeadSHA: "a"}) // the retry, alone
	g.expectStarts(t, 1)
	q.enqueue(api.PR{Number: 1, HeadSHA: "a"}) // coalesces into the run
	q.enqueue(api.PR{Number: 2, HeadSHA: "a"}) // routine
	g.expectNoStart(t, "a routine render must wait for the retry")
	g.release[1] <- struct{}{}
	g.expectStarts(t, 1, 2) // the trailing render and the routine one, together
	g.release[1] <- struct{}{}
	g.release[2] <- struct{}{}
	q.wait()
}

// TestQueue_StoppedHeadRunHoldsToken verifies a run that starts on a stopped
// head holds the sweep token although that head never renders: a newer head
// coalesced into the run renders in it, and must not overlap another sweeping
// render.
func TestQueue_StoppedHeadRunHoldsToken(t *testing.T) {
	t.Parallel()
	st := newStore()
	var q *queue
	tokenHeld := make(chan bool, 1)
	diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
		tokenHeld <- len(q.sweepToken) == 1
		return api.DiffResult{PRNumber: pr.Number, HeadSHA: pr.HeadSHA}, nil
	}
	// The stopped head's failure is reported while its run is in flight, so a
	// push arriving then coalesces into the run.
	report := func(pr api.PR, s api.JobStatus, _ *api.Signals, _ string) {
		if s == api.JobError {
			q.enqueue(api.PR{Number: pr.Number, HeadSHA: "b"})
		}
	}
	st.upsertPR(api.PR{Number: 1, HeadSHA: "a"}, false)
	st.renders[1] = persist.RenderMark{HeadSHA: "a", Interrupted: renderInterruptedMax}
	q = newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 2, st.sweeping, report)
	q.enqueue(api.PR{Number: 1, HeadSHA: "a"})
	if held := <-tokenHeld; !held {
		t.Error("the newer head rendered without the sweep token")
	}
	q.wait()
}

// TestQueue_SerializesSweepingRenders verifies the sweep token: renders
// the classifier marks sweeping run at most one at a time (their peak memory
// scales with the whole repo, so stacking them into every worker slot OOMs the
// pod), while routine renders keep the full concurrency alongside them.
func TestQueue_SerializesSweepingRenders(t *testing.T) {
	t.Parallel()
	started := make(chan int, 10)
	release := make(chan struct{})

	diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
		started <- pr.Number
		<-release
		return api.DiffResult{PRNumber: pr.Number}, nil
	}

	st := newStore()
	sweeping := func(pr api.PR) bool { return pr.Number != 3 } // 1 and 2 are repo-wide, 3 is routine
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 3, sweeping, nil)

	for _, n := range []int{1, 2, 3} {
		st.upsertPR(api.PR{Number: n}, false)
		q.enqueue(api.PR{Number: n})
	}

	// Exactly two renders may start: the routine PR 3 and ONE of the sweeping
	// pair — the other sweeping render must wait for the token even though a
	// third worker slot is free.
	running := map[int]bool{<-started: true, <-started: true}
	if !running[3] {
		t.Fatalf("the routine render must not be blocked by sweeping ones; running = %v", running)
	}
	if running[1] && running[2] {
		t.Fatal("both sweeping renders started concurrently; want them serialized")
	}
	select {
	case n := <-started:
		t.Fatalf("render %d started while a sweeping render held the token", n)
	case <-time.After(100 * time.Millisecond):
	}

	release <- struct{}{} // finish the two in flight; the token frees up...
	release <- struct{}{}
	<-started // ...and the second sweeping render starts
	release <- struct{}{}

	for n := 1; n <= 3; n++ {
		waitTerminal(t, st, n)
	}
}

// TestQueue_SweepingWaiterUnblocksOnShutdown verifies a sweeping render parked
// on the sweep token bails out when the run context is cancelled, so shutdown
// isn't held hostage by a render that never got to start.
func TestQueue_SweepingWaiterUnblocksOnShutdown(t *testing.T) {
	t.Parallel()
	started := make(chan int, 10)
	release := make(chan struct{})

	diff := func(_ context.Context, pr api.PR) (api.DiffResult, error) {
		started <- pr.Number
		<-release
		return api.DiffResult{PRNumber: pr.Number}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	st := newStore()
	sweeping := func(api.PR) bool { return true }
	q := newQueue(ctx, diff, st, nil, nil, newMetrics(), discardLog(), 2, sweeping, nil)

	st.upsertPR(api.PR{Number: 1}, false)
	st.upsertPR(api.PR{Number: 2}, false)
	q.enqueue(api.PR{Number: 1})
	<-started                    // PR 1 holds the sweep token
	q.enqueue(api.PR{Number: 2}) // PR 2 parks on the token

	cancel()       // shutdown: the waiter must give up the token wait...
	close(release) // ...and the in-flight render finishes
	q.wait()       // must return; would hang if the waiter leaked
}

// TestQueue_ClosingRejectsNewWork verifies the shutdown gate: once wait() has
// marked the queue closing, enqueue is a no-op — it starts no render and records
// nothing. That gate (wg.Add only while holding mu and not closing) is what keeps
// a refresh tick or webhook landing mid-drain from racing wg.Add against wg.Wait
// or leaking a job past shutdown.
func TestQueue_ClosingRejectsNewWork(t *testing.T) {
	t.Parallel()
	diff := func(context.Context, api.PR) (api.DiffResult, error) {
		t.Error("a render started after the queue was marked closing")
		return api.DiffResult{}, nil
	}
	st := newStore()
	q := newQueue(context.Background(), diff, st, nil, nil, newMetrics(), discardLog(), 1, nil, nil)

	q.wait() // no in-flight work: returns at once and marks the queue closing
	q.enqueue(api.PR{Number: 1})

	if _, ok := st.get(1); ok {
		t.Fatal("enqueue on a closing queue must not record the PR")
	}
	q.wait() // must still return; would block here if enqueue had started a render
}
