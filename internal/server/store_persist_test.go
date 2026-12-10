package server

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/persist"
	"github.com/home-operations/konflate/internal/prfilter"
)

// TestStore_PersistsAcrossRestart simulates a pod restart: a store that wrote
// its rendered diffs to a state dir is replaced by a fresh store pointed at the
// same dir, and the open PR (with its diff) and the merged shelf both come back
// — exactly what issue #80 asks for. Removing/pruning evicts from disk too.
func TestStore_PersistsAcrossRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	open := func() *store {
		p, err := persist.New(dir, discardLog())
		if err != nil {
			t.Fatalf("persist.New: %v", err)
		}
		s := newStore()
		s.loadFrom(p, discardLog())
		return s
	}

	// First process: render an open PR (#1) and render-then-merge another (#2).
	s1 := open()
	s1.upsertPR(api.PR{Number: 1, HeadSHA: "a", Open: true}, false)
	s1.setResult(1, api.DiffResult{
		PRNumber: 1, HeadSHA: "a", Warnings: []api.Warning{{Level: api.LevelCaution}}, RenderedParents: sweepingRenderedMin,
	})
	s1.upsertPR(api.PR{Number: 2, HeadSHA: "b", Open: true}, false)
	s1.setResult(2, api.DiffResult{PRNumber: 2, HeadSHA: "b"})
	s1.markClosed(2, s1.now())

	// Second process: a brand-new store loads from the same state dir.
	s2 := open()
	if got := s2.list(); len(got) != 2 {
		t.Fatalf("restored %d PRs, want 2", len(got))
	}

	// #1 is back open, ready, with its diff — and its recomputed signals.
	e1, ok := s2.get(1)
	if !ok || e1.Status != api.JobReady || e1.Diff == nil || e1.Diff.HeadSHA != "a" {
		t.Fatalf("PR #1 not restored with its diff: ok=%v %+v", ok, e1)
	}
	if pr1 := prStatus(s2, 1); pr1.ClosedAt != nil || pr1.Signals == nil || pr1.Signals.Caution != 1 {
		t.Fatalf("PR #1 should be open with recomputed signals; got %+v", pr1)
	}
	// Its next render is classified from the restored diff.
	if !s2.sweeping(api.PR{Number: 1}) {
		t.Fatal("PR #1's sweeping classification must survive a restart")
	}

	// #2 is back on the merged shelf (ClosedAt set), frozen at its diff.
	if pr2 := prStatus(s2, 2); pr2.ClosedAt == nil || !pr2.Merged {
		t.Fatalf("PR #2 should be restored as merged; got %+v", pr2)
	}

	// remove() also deletes the file, so a later restart doesn't resurrect it.
	s2.remove(1)
	if _, ok := open().get(1); ok {
		t.Fatal("a removed PR must not reload after a restart")
	}
}

// restarts drives one state dir through store restarts, the way the process
// exiting and starting again does.
type restarts struct {
	t   *testing.T
	dir string
	s   *store
}

func newRestarts(t *testing.T) *restarts {
	r := &restarts{t: t, dir: t.TempDir()}
	r.restart()
	return r
}

func (r *restarts) restart() {
	p, err := persist.New(r.dir, discardLog())
	if err != nil {
		r.t.Fatalf("persist.New: %v", err)
	}
	r.s = newStore()
	r.s.loadFrom(p, discardLog())
}

// exitMidRender starts pr's render and exits before it finishes.
func (r *restarts) exitMidRender(pr api.PR) {
	r.s.startRender(pr)
	r.restart()
}

// TestStore_InterruptedRenders covers the render ledger across restarts: a
// render still marked running when a new store loads the state dir was cut
// short, and the PR's ledger entry decides how its next render runs.
func TestStore_InterruptedRenders(t *testing.T) {
	t.Parallel()
	a, b := api.PR{Number: 1, HeadSHA: "a"}, api.PR{Number: 1, HeadSHA: "b"}
	exits := func(pr api.PR, n int) func(*restarts) {
		return func(r *restarts) {
			for range n {
				r.exitMidRender(pr)
			}
		}
	}
	cases := []struct {
		name            string
		history         func(r *restarts)
		pr              api.PR
		wantInterrupted int
		wantSweeping    bool
		wantMark        bool // the ledger still holds an entry for the PR
	}{
		{"never interrupted", func(*restarts) {}, a, 0, false, false},
		{"one exit mid-render", exits(a, 1), a, 1, true, true},
		{"a restart with no render running adds nothing", func(r *restarts) { exits(a, 1)(r); r.restart() }, a, 1, true, true},
		{
			name: "a graceful shutdown neither counts nor clears",
			history: func(r *restarts) {
				exits(a, 1)(r)
				r.s.startRender(a)
				r.s.finishRender(a, true)
				r.restart()
			},
			pr: a, wantInterrupted: 1, wantSweeping: true, wantMark: true,
		},
		{"a graceful shutdown with no streak leaves nothing", func(r *restarts) { r.s.startRender(a); r.s.finishRender(a, true); r.restart() }, a, 0, false, false},
		// The queue fails the head without rendering it, but its run still takes
		// the token: a forced re-render or a newer head can render in it.
		{"the limit", exits(a, renderInterruptedMax), a, renderInterruptedMax, true, true},
		{"a new head of an interrupted PR is sweeping", exits(a, renderInterruptedMax), b, 0, true, true},
		{"a new head starts its own streak", func(r *restarts) { exits(a, 2)(r); exits(b, 1)(r) }, b, 1, true, true},
		{
			name: "a finished render ends the streak",
			history: func(r *restarts) {
				exits(a, 1)(r)
				r.s.startRender(a)
				r.s.finishRender(a, false)
				r.restart()
			},
			pr: a,
		},
		{
			name:            "a forced re-render gives a stopped head one more try",
			history:         func(r *restarts) { exits(a, renderInterruptedMax)(r); r.s.retryInterrupted(1) },
			pr:              a,
			wantInterrupted: renderInterruptedMax - 1, wantSweeping: true, wantMark: true,
		},
		{"a forced re-render leaves a head under the limit alone", func(r *restarts) { exits(a, 1)(r); r.s.retryInterrupted(1) }, a, 1, true, true},
		{
			name: "a merged PR drops its entry",
			history: func(r *restarts) {
				exits(a, 1)(r)
				r.s.upsertPR(a, false)
				r.s.markClosed(1, r.s.now())
			},
			pr: a,
		},
		{"a removed PR drops its entry", func(r *restarts) { exits(a, 1)(r); r.s.upsertPR(a, false); r.s.remove(1) }, a, 0, false, false},
		{"a crash is not a clean exit", func(r *restarts) { exits(a, renderInterruptedMax)(r); r.restart() }, a, renderInterruptedMax, true, true},
		{
			name:            "a graceful restart gives a stopped head one more try",
			history:         func(r *restarts) { exits(a, renderInterruptedMax)(r); r.s.markCleanExit(); r.restart() },
			pr:              a,
			wantInterrupted: renderInterruptedMax - 1, wantSweeping: true, wantMark: true,
		},
		{
			// The extra try dies too; a restart after that is no clean exit.
			name: "a clean exit counts once",
			history: func(r *restarts) {
				exits(a, renderInterruptedMax)(r)
				r.s.markCleanExit()
				r.restart()
				exits(a, 1)(r)
				r.restart()
			},
			pr:              a,
			wantInterrupted: renderInterruptedMax, wantSweeping: true, wantMark: true,
		},
		{
			name:            "a running mark counts despite a clean-exit record",
			history:         func(r *restarts) { exits(a, 1)(r); r.s.startRender(a); r.s.markCleanExit(); r.restart() },
			pr:              a,
			wantInterrupted: 2, wantSweeping: true, wantMark: true,
		},
		{
			name:            "a crash after the extra try stops the head again",
			history:         func(r *restarts) { exits(a, renderInterruptedMax)(r); r.s.markCleanExit(); r.restart(); exits(a, 1)(r) },
			pr:              a,
			wantInterrupted: renderInterruptedMax, wantSweeping: true, wantMark: true,
		},
		{"a clean exit leaves a head under the limit alone", func(r *restarts) { exits(a, 1)(r); r.s.markCleanExit(); r.restart() }, a, 1, true, true},
		{
			// A PR merged mid-render whose process then exits keeps a streak
			// on its closed job until pruning drops it.
			name: "pruning a merged PR drops its entry",
			history: func(r *restarts) {
				r.s.upsertPR(a, false)
				r.s.markClosed(1, r.s.now().Add(-time.Hour))
				exits(a, 1)(r)
				r.s.pruneClosed(r.s.now(), time.Minute, 0)
			},
			pr: a,
		},
		{
			// Forgetting a PR mid-render must not hide that render's exit.
			name: "a closed PR's running render still counts",
			history: func(r *restarts) {
				exits(a, 1)(r)
				r.s.startRender(a)
				r.s.forgetRenders(1)
				r.restart()
			},
			pr: a, wantInterrupted: 1, wantSweeping: true, wantMark: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRestarts(t)
			tc.history(r)
			if got, _ := r.s.interruptions(tc.pr); got != tc.wantInterrupted {
				t.Errorf("interruptions = %d, want %d", got, tc.wantInterrupted)
			}
			if got := r.s.sweeping(tc.pr); got != tc.wantSweeping {
				t.Errorf("sweeping = %v, want %v", got, tc.wantSweeping)
			}
			r.s.rendersMu.Lock()
			mark, ok := r.s.renders[tc.pr.Number]
			r.s.rendersMu.Unlock()
			if ok != tc.wantMark {
				t.Errorf("ledger entry = %+v (present %v), want present %v", mark, ok, tc.wantMark)
			}
			if mark.Running {
				t.Errorf("ledger entry %+v still running after the history ended", mark)
			}
			// The file always says what the store holds.
			p, err := persist.New(r.dir, discardLog())
			if err != nil {
				t.Fatalf("persist.New: %v", err)
			}
			r.s.rendersMu.Lock()
			held := maps.Clone(r.s.renders)
			r.s.rendersMu.Unlock()
			if onDisk := p.LoadRenders(); !maps.Equal(onDisk, held) {
				t.Errorf("renders.json holds %+v, the store %+v", onDisk, held)
			}
		})
	}
}

// TestStore_StartupRetries covers which head a start retries (see
// takeStartupRetry): any a process exit cut short, one at the limit included,
// asked for once.
func TestStore_StartupRetries(t *testing.T) {
	t.Parallel()
	a, b := api.PR{Number: 1, HeadSHA: "a"}, api.PR{Number: 1, HeadSHA: "b"}
	stop := func(r *restarts) {
		for range renderInterruptedMax {
			r.exitMidRender(a)
		}
	}
	cases := []struct {
		name    string
		history func(r *restarts)
		pr      api.PR
		want    bool
	}{
		{"never interrupted", func(*restarts) {}, a, false},
		{"one exit mid-render", func(r *restarts) { r.exitMidRender(a) }, a, true},
		{"another head", func(r *restarts) { r.exitMidRender(a) }, b, false},
		{"a restart before the retry keeps it", func(r *restarts) { r.exitMidRender(a); r.restart() }, a, true},
		{"the limit", stop, a, true},
		{"a restart keeps a stopped head's retry", func(r *restarts) { stop(r); r.restart() }, a, true},
		{"a graceful restart retries a stopped head", func(r *restarts) { stop(r); r.s.markCleanExit(); r.restart() }, a, true},
		{"the queue taking the PR on uses it up", func(r *restarts) { r.exitMidRender(a); r.s.dropStartupRetry(1) }, a, false},
		{"asking for another head uses it up", func(r *restarts) { r.exitMidRender(a); r.s.takeStartupRetry(b) }, a, false},
		{
			name: "a merged PR drops it",
			history: func(r *restarts) {
				r.exitMidRender(a)
				r.s.upsertPR(a, false)
				r.s.markClosed(1, r.s.now())
			},
			pr: a,
		},
		{"a removed PR drops it", func(r *restarts) { r.exitMidRender(a); r.s.upsertPR(a, false); r.s.remove(1) }, a, false},
		{
			name: "pruning a merged PR drops it",
			history: func(r *restarts) {
				r.s.upsertPR(a, false)
				r.s.markClosed(1, r.s.now().Add(-time.Hour))
				r.exitMidRender(a)
				r.s.pruneClosed(r.s.now(), time.Minute, 0)
			},
			pr: a,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRestarts(t)
			tc.history(r)
			if got := r.s.takeStartupRetry(tc.pr); got != tc.want {
				t.Errorf("takeStartupRetry = %v, want %v", got, tc.want)
			}
			if r.s.takeStartupRetry(tc.pr) {
				t.Error("a startup retry was taken twice")
			}
		})
	}
}

// TestStore_SkipsUnchangedWrites verifies the staleness backstop's identical
// re-render is a no-op on disk: we delete the file behind the store's back, and
// because the content digest is unchanged the store must not recreate it — only
// a genuinely different diff rewrites.
func TestStore_SkipsUnchangedWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p, err := persist.New(dir, discardLog())
	if err != nil {
		t.Fatalf("persist.New: %v", err)
	}
	s := newStore()
	s.loadFrom(p, discardLog())

	s.upsertPR(api.PR{Number: 1, HeadSHA: "a", Open: true}, false)
	s.setResult(1, api.DiffResult{PRNumber: 1, HeadSHA: "a"})

	file := filepath.Join(dir, "1.json.zst")
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("first render should have written the file: %v", err)
	}

	// Delete it out from under the store; an identical re-render must NOT rewrite.
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove: %v", err)
	}
	s.setResult(1, api.DiffResult{PRNumber: 1, HeadSHA: "a"})
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("an identical re-render must not rewrite the file")
	}

	// A genuinely different diff is persisted again.
	s.setResult(1, api.DiffResult{PRNumber: 1, HeadSHA: "a", Warnings: []api.Warning{{}}})
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("a changed diff should rewrite the file: %v", err)
	}
}

// TestStore_LoadDoesNotSeedDigest documents the cold-start trade: loadFrom
// deliberately leaves savedDigest zero rather than re-marshal every multi-MB
// record at boot just to seed it. The cost is that the FIRST re-render of a
// restored PR rewrites even when the diff is identical (then it stabilises) —
// the inverse of TestStore_SkipsUnchangedWrites, which is the in-process case.
func TestStore_LoadDoesNotSeedDigest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	newP := func() *persist.Store {
		p, err := persist.New(dir, discardLog())
		if err != nil {
			t.Fatalf("persist.New: %v", err)
		}
		return p
	}

	// Process 1: render and persist an open PR.
	s1 := newStore()
	s1.loadFrom(newP(), discardLog())
	s1.upsertPR(api.PR{Number: 1, HeadSHA: "a", Open: true}, false)
	s1.setResult(1, api.DiffResult{PRNumber: 1, HeadSHA: "a"})

	// Process 2: a fresh store loads it; savedDigest is intentionally not seeded.
	s2 := newStore()
	s2.loadFrom(newP(), discardLog())

	file := filepath.Join(dir, "1.json.zst")
	if err := os.Remove(file); err != nil { // delete behind the store's back
		t.Fatalf("remove: %v", err)
	}
	// An identical re-render after the "restart" must rewrite — proving the digest
	// was not seeded at load (contrast the in-process no-op above).
	s2.setResult(1, api.DiffResult{PRNumber: 1, HeadSHA: "a"})
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("first post-restart re-render should rewrite the file: %v", err)
	}
}

// TestServer_DropsFilteredOnLoad verifies the persistence ⨯ PR-filter
// interaction: a merged-shelf entry restored from disk that the *current* filter
// excludes (a fork, after the operator tightens to !pr.fork) is dropped on load
// — and its file deleted — even though the merged shelf is never re-listed.
func TestServer_DropsFilteredOnLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p, err := persist.New(dir, discardLog())
	if err != nil {
		t.Fatalf("persist.New: %v", err)
	}
	now := time.Now()
	save := func(rec persist.Record) {
		if err := p.Save(rec); err != nil {
			t.Fatalf("Save #%d: %v", rec.PR.Number, err)
		}
	}
	// As if a previous run (forks allowed) persisted a merged non-fork and a
	// merged fork PR.
	save(persist.Record{PR: api.PR{Number: 1, Merged: true}, Status: api.JobReady, Result: &api.DiffResult{PRNumber: 1}, ClosedAt: now})
	save(persist.Record{PR: api.PR{Number: 2, Merged: true, Fork: true}, Status: api.JobReady, Result: &api.DiffResult{PRNumber: 2}, ClosedAt: now})

	cfg := ghCfg("tok")
	cfg.StateDir = dir
	prg, err := prfilter.Compile("!pr.fork") // forks now excluded
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	cfg.PRFilter = prg

	s := newTestServer(t, cfg, &fakeProvider{}, okEngine())

	if _, ok := s.store.get(1); !ok {
		t.Error("non-fork merged PR #1 should be restored")
	}
	if _, ok := s.store.get(2); ok {
		t.Error("fork merged PR #2 should be dropped on load (filter excludes forks)")
	}
	if _, err := os.Stat(filepath.Join(dir, "2.json.zst")); !os.IsNotExist(err) {
		t.Error("the dropped PR's file should be deleted from disk")
	}
}

// prStatus finds a PR in the store's list (helper for the test).
func prStatus(s *store, number int) api.PRStatus {
	for _, p := range s.list() {
		if p.Number == number {
			return p
		}
	}
	return api.PRStatus{}
}

// TestStore_FailedPersistRetriesNextRender verifies savedDigest is committed only
// after a successful save: a render whose persist fails must not advance the
// digest, so a later identical re-render actually writes — rather than skipping
// it as "already on disk" and stranding stale content for a restart to restore.
func TestStore_FailedPersistRetriesNextRender(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	reopen := func() *store {
		p, err := persist.New(dir, discardLog())
		if err != nil {
			t.Fatalf("persist.New: %v", err)
		}
		s := newStore()
		s.loadFrom(p, discardLog())
		return s
	}

	s := reopen()
	s.upsertPR(api.PR{Number: 1, Open: true}, false)
	s.setResult(1, api.DiffResult{PRNumber: 1, ChromaCSS: ".v1{}"}) // persisted

	// Make the next persist fail by removing the state dir out from under it.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	s.setResult(1, api.DiffResult{PRNumber: 1, ChromaCSS: ".v2{}"}) // save fails; digest must not advance

	// Persistence works again; the identical re-render must now actually write v2
	// (it would be wrongly skipped if savedDigest had advanced before the failed save).
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s.setResult(1, api.DiffResult{PRNumber: 1, ChromaCSS: ".v2{}"})

	env, ok := reopen().get(1)
	if !ok || env.Diff == nil {
		t.Fatalf("PR 1 not restored from disk after the retry: ok=%v", ok)
	}
	if env.Diff.ChromaCSS != ".v2{}" {
		t.Fatalf("disk holds %q, want .v2{} — the failed persist must be retried, not skipped", env.Diff.ChromaCSS)
	}
}
