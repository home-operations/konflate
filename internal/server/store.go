package server

import (
	"cmp"
	"encoding/json"
	"hash/fnv"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/persist"
)

// job is the stored state of one pull request's diff computation.
type job struct {
	pr api.PR
	// hidden marks a PR the CEL filter excludes: it is still tracked and listed
	// (greyed, under the "hidden" pill) but never enqueued for rendering, so a
	// fork's untrusted code never runs. Re-evaluated on every upsert.
	hidden  bool
	status  api.JobStatus
	result  *api.DiffResult
	signals *api.Signals
	// checks is the PR head's CI rollup (the forge's red/amber/green), refreshed
	// on the poll (and, later, status webhooks) independently of the diff job.
	// nil = no checks reported or not yet fetched.
	checks  *api.CheckRollup
	errMsg  string
	updated time.Time
	// closedAt is set once the PR has left the forge's open set (merged); zero
	// while open. A closed job keeps its last rendered diff frozen and is never
	// re-enqueued, and is pruned from the "recently merged" shelf by retention.
	closedAt time.Time
	// renderedAt is when this PR's diff last finished rendering (success or
	// error), zero until the first render. The refresh loop re-renders an open PR
	// once this is older than the refresh interval — the missed-webhook backstop.
	renderedAt time.Time
	// refreshErr holds the message from the most recent failed re-render while an
	// earlier diff is still shown; empty after a success. Lets the UI flag
	// "couldn't refresh" without discarding the last-good diff.
	refreshErr string
	// lastFailMsg is the most recent render-failure message, kept solely to
	// de-duplicate failure logs: the queue logs a new failure once, then demotes
	// identical repeats to debug so a chronically-broken PR doesn't re-warn every
	// refresh. Unlike errMsg it survives the setStatus(JobRunning) reset, so the
	// dedup spans render attempts; it is cleared on a successful render and dies
	// with the job, so unlike a queue-side map it can't leak across the PR's life.
	lastFailMsg string
	// savedDigest is the content hash (timestamps excluded) of what's currently
	// on disk for this PR. The staleness backstop re-renders open PRs ~every
	// interval even when nothing changed; comparing against this skips rewriting
	// an identical multi-MB diff each time.
	savedDigest uint64
	// digest is the same content hash for the CURRENT in-memory diff. Unlike
	// savedDigest (which only advances on a successful save) it is updated on every
	// render, so it always reflects what a reader would receive — it backs the diff
	// ETag, so a changed body revalidates even while persistence is failing. Both
	// are zero until the first render / after a reload.
	digest uint64
}

// store is the in-memory, concurrency-safe record of every known PR and the
// state of its diff. It is the single source of truth the HTTP handlers read
// from; the queue writes to it as jobs progress.
type store struct {
	mu   sync.RWMutex
	now  func() time.Time
	jobs map[int]*job
	// persist (nil = durability disabled) writes each rendered/merged job to disk
	// and is reloaded at startup; log records its rare I/O failures. Both are set
	// once by loadFrom before the server starts serving, then only read, so the
	// save/del helpers may touch them after releasing s.mu.
	persist *persist.Store
	log     *slog.Logger

	// renders is the render ledger (see persist.RenderMark): the renders in
	// flight, and the heads whose renders a process exit cut short. rendersMu
	// guards it and is held across each write, so the file never steps back to
	// an older state. Never take mu while holding rendersMu.
	rendersMu sync.Mutex
	renders   map[int]persist.RenderMark
	// startupRetries holds, by PR, the head loadFrom found cut short, until a
	// list takes it (see takeStartupRetry), the queue takes the PR on (see
	// dropStartupRetry), or the PR leaves the open set. Guarded by rendersMu.
	startupRetries map[int]string
}

func newStore() *store {
	return &store{now: time.Now, jobs: map[int]*job{}, renders: map[int]persist.RenderMark{}}
}

// loadFrom attaches a persistence store and restores the records it holds into
// this (freshly built, empty) store. Records are restored verbatim; the next
// refresh reconciles them against the forge — an open PR is queued only if its
// head advanced or a process exit cut a render of its head short, a merged PR
// is dropped only once past retention. Signals are recomputed from the diff
// rather than persisted. Call once, at startup.
func (s *store) loadFrom(p *persist.Store, log *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.persist = p
	s.log = log
	for _, rec := range p.Load() {
		j := &job{
			pr:         rec.PR,
			status:     rec.Status,
			result:     rec.Result,
			errMsg:     rec.ErrMsg,
			refreshErr: rec.RefreshErr,
			updated:    rec.Updated,
			closedAt:   rec.ClosedAt,
			renderedAt: rec.RenderedAt,
		}
		if rec.Result != nil {
			j.signals = computeSignals(rec.Result)
		}
		// savedDigest is left zero (unknown) on load: seeding it would re-marshal
		// every multi-MB record at startup — a second full pass on top of the decode
		// persist.Load just did — purely to skip the first post-restart rewrite. Not
		// worth it: leaving it zero costs at most one rewrite per PR on its first
		// re-render after a restart, then it stabilises, whereas the marshal is paid
		// for the whole shelf on every boot (the load path is the cold-start cost).
		s.jobs[rec.PR.Number] = j
	}

	// A render still marked running was cut short when the last process exited
	// mid-render, most likely out of memory, whatever else the state dir says.
	// After a clean exit (a graceful restart, such as one that gives konflate
	// more memory), a head the queue stopped rendering gets one more try (see
	// renderInterruptedMax).
	clean := p.TakeCleanExit()
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	s.renders = p.LoadRenders()
	changed := false
	for number, mark := range s.renders {
		switch {
		case mark.Running:
			mark.Running, mark.Interrupted = false, mark.Interrupted+1
			log.Warn("a render was cut short by konflate exiting",
				"pr", number, "head", mark.HeadSHA, "interrupted", mark.Interrupted)
		case clean && mark.Interrupted >= renderInterruptedMax:
			mark.Interrupted = renderInterruptedMax - 1
			log.Info("a graceful restart gives a stopped head one more try", "pr", number, "head", mark.HeadSHA)
		default:
			continue
		}
		s.renders[number] = mark
		changed = true
	}
	if changed {
		s.saveRendersLocked()
	}
	// Every head the ledger holds now is one a process exit cut short. Each is
	// queued when its PR is next listed (see takeStartupRetry), even one whose
	// stored diff reads as current.
	s.startupRetries = make(map[int]string, len(s.renders))
	for number, mark := range s.renders {
		s.startupRetries[number] = mark.HeadSHA
	}
}

// markCleanExit records that this process is exiting with every render
// finished or cancelled (see loadFrom). A no-op when durability is disabled.
func (s *store) markCleanExit() {
	if s.persist == nil {
		return
	}
	if err := s.persist.MarkCleanExit(); err != nil && s.log != nil {
		s.log.Warn("persist clean exit", "error", err)
	}
}

// record snapshots a job into its durable form. Held under the store lock.
func (j *job) record() persist.Record {
	return persist.Record{
		PR:         j.pr,
		Status:     j.status,
		Result:     j.result,
		ErrMsg:     j.errMsg,
		RefreshErr: j.refreshErr,
		Updated:    j.updated,
		ClosedAt:   j.closedAt,
		RenderedAt: j.renderedAt,
	}
}

// contentDigest hashes the parts of a record that define its persisted content,
// excluding the volatile Updated/RenderedAt timestamps. Two renders of the same
// PR that produce the same diff (the common staleness-backstop case) hash equal,
// so the store can skip rewriting the file; a real change (diff moved, merged,
// metadata edited) hashes differently and is persisted.
// resultJSON is rec.Result already serialized (nil when there is none); the whole
// record is never re-marshaled, so the multi-MB result is walked once by the caller
// and folded in here as raw bytes.
func contentDigest(rec persist.Record, resultJSON []byte) uint64 {
	rec.Updated, rec.RenderedAt = time.Time{}, time.Time{}
	rec.Result = nil // hashed via resultJSON below rather than re-marshaled
	h := fnv.New64a()
	b, _ := json.Marshal(rec) // metadata only now — small
	_, _ = h.Write(b)
	_, _ = h.Write(resultJSON)
	return h.Sum64()
}

// save / del run the persistence I/O. Callers snapshot under s.mu, release it,
// then call these — the file write/remove never holds the store lock. No-ops
// when durability is disabled.
func (s *store) save(rec persist.Record, resultJSON json.RawMessage) error {
	if s.persist == nil {
		return nil
	}
	if err := s.persist.SaveEncoded(rec, resultJSON); err != nil {
		if s.log != nil {
			s.log.Warn("persist render", "pr", rec.PR.Number, "error", err)
		}
		return err
	}
	return nil
}

func (s *store) del(number int) {
	if s.persist == nil {
		return
	}
	if err := s.persist.Delete(number); err != nil && s.log != nil {
		s.log.Warn("persist delete", "pr", number, "error", err)
	}
}

// saveRendersLocked writes the render ledger. Held under rendersMu, so writes
// land in the order the ledger changed. A no-op when durability is disabled.
func (s *store) saveRendersLocked() {
	if s.persist == nil {
		return
	}
	if err := s.persist.SaveRenders(s.renders); err != nil && s.log != nil {
		s.log.Warn("persist render ledger", "error", err)
	}
}

// startRender marks pr's render as running, so a process exit before
// finishRender records it as cut short at the next start. A new head starts
// a new streak.
func (s *store) startRender(pr api.PR) {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	mark := s.renders[pr.Number]
	if mark.HeadSHA != pr.HeadSHA {
		mark = persist.RenderMark{HeadSHA: pr.HeadSHA}
	}
	mark.Running = true
	s.renders[pr.Number] = mark
	s.saveRendersLocked()
}

// finishRender clears pr's running mark. A render that reached an outcome,
// success or failure, fit in the process, so it ends the head's streak; one a
// shutdown cancelled keeps the streak without adding to it.
func (s *store) finishRender(pr api.PR, cancelled bool) {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	mark, ok := s.renders[pr.Number]
	if !ok {
		return
	}
	if cancelled && mark.Interrupted > 0 {
		mark.Running = false
		s.renders[pr.Number] = mark
	} else {
		delete(s.renders, pr.Number)
	}
	s.saveRendersLocked()
}

// retryInterrupted gives a head the queue stopped rendering (see
// renderInterruptedMax) one more try, still serialized: a forced re-render,
// for one after konflate got more memory.
func (s *store) retryInterrupted(number int) {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	mark, ok := s.renders[number]
	if !ok || mark.Interrupted < renderInterruptedMax {
		return
	}
	mark.Interrupted = renderInterruptedMax - 1
	s.renders[number] = mark
	s.saveRendersLocked()
}

// forgetRenders drops the ledger entry and startup retry of a PR that left the
// open set. A render still running keeps its mark, without a streak, until
// finishRender.
func (s *store) forgetRenders(number int) {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	delete(s.startupRetries, number)
	mark, ok := s.renders[number]
	if !ok || (mark.Running && mark.Interrupted == 0) {
		return
	}
	if mark.Running {
		mark.Interrupted = 0
		s.renders[number] = mark
	} else {
		delete(s.renders, number)
	}
	s.saveRendersLocked()
}

// takeStartupRetry reports whether pr's head is one loadFrom found cut short,
// so the caller queues it although a diff stored for that head reads as
// current: the queue renders it again or, at renderInterruptedMax, records why
// it stopped. It answers once per PR, whatever the head: a second enqueue
// while the retry waits its turn would render the head twice.
func (s *store) takeStartupRetry(pr api.PR) bool {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	head, ok := s.startupRetries[pr.Number]
	delete(s.startupRetries, pr.Number)
	return ok && head == pr.HeadSHA
}

// dropStartupRetry drops PR number's startup retry, whatever its head, once
// the queue takes the PR on (see queue.enqueue).
func (s *store) dropStartupRetry(number int) {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	delete(s.startupRetries, number)
}

// interruptions is how many renders of pr's head in a row a process exit cut
// short, and whether a render of another head of the PR was cut short.
func (s *store) interruptions(pr api.PR) (n int, otherHead bool) {
	s.rendersMu.Lock()
	defer s.rendersMu.Unlock()
	mark, ok := s.renders[pr.Number]
	switch {
	case !ok || mark.Interrupted == 0:
		return 0, false
	case mark.HeadSHA != pr.HeadSHA:
		return 0, true
	}
	return mark.Interrupted, false
}

// upsertPR records (or refreshes) a PR's metadata. A PR seen for the first time
// starts in the pending state; an already-tracked PR keeps its current status
// (including a merged-shelf freeze) but takes the new metadata (title/labels/head
// may have changed). It never un-shelves: a stale "open" snapshot from a point
// fetch (a delayed webhook refreshPR racing a merge) must not revive a just-merged
// PR — reopens are un-shelved only by the authoritative open-list path (markOpen).
func (s *store) upsertPR(pr api.PR, hidden bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[pr.Number]
	if j == nil {
		s.jobs[pr.Number] = &job{pr: pr, status: api.JobPending, updated: s.now(), hidden: hidden}
		return
	}
	j.pr = pr
	j.hidden = hidden
	j.updated = s.now()
}

// markOpen records a PR the current forge open-list reports as open. Like upsertPR
// it creates/refreshes the job, but — because the list is the authoritative open
// set — it also un-shelves a PR previously frozen as merged (a reopen), returning
// true so the caller re-renders it. Point fetches use upsertPR (which preserves
// the shelf), so only a full re-list can revive a merged PR; that keeps a stale
// point "open" snapshot from racing markClosed to un-shelve one. refreshList is
// serialized, so two overlapping lists can't interleave an un-shelve with a close.
func (s *store) markOpen(pr api.PR, hidden bool) (reopened bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[pr.Number]
	if j == nil {
		s.jobs[pr.Number] = &job{pr: pr, status: api.JobPending, updated: s.now(), hidden: hidden}
		return false
	}
	if !j.closedAt.IsZero() {
		j.closedAt = time.Time{} // reopened — the authoritative open list includes it again
		reopened = true
	}
	j.pr = pr
	j.hidden = hidden
	j.updated = s.now()
	return reopened
}

// setChecks updates a PR's CI rollup, reporting whether it actually changed so
// the caller only broadcasts real transitions. A CheckNone rollup clears it
// (stored as nil, so the list omits the field). No-op for an unknown PR.
func (s *store) setChecks(number int, r api.CheckRollup) (changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[number]
	if j == nil {
		return false
	}
	var next *api.CheckRollup
	if r.State != api.CheckNone {
		next = &r
	}
	if checksEqual(j.checks, next) {
		return false
	}
	j.checks = next
	return true
}

// checksEqual compares two rollup pointers by value (both nil → equal).
func checksEqual(a, b *api.CheckRollup) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// prByHeadSHA finds the open PR whose head commit is sha, for routing a
// CI-status webhook to the right rollup refresh. Closed (merged/frozen) jobs are
// skipped — a status for a merged PR's old head shouldn't revive it.
func (s *store) prByHeadSHA(sha string) (api.PR, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, j := range s.jobs {
		if j.closedAt.IsZero() && j.pr.HeadSHA == sha {
			return j.pr, true
		}
	}
	return api.PR{}, false
}

// setStatus transitions a known, still-open PR to status. It no-ops for a PR the
// store no longer knows — one dropped (abandoned/pruned) while its render sat
// queued behind the semaphore — and for one frozen on the merged shelf: a render
// enqueued before the PR left the open set must neither recreate nor revive it.
// (upsertPR/markOpen are the only creators, and a PR is always recorded before it
// is enqueued, so a nil job here means the PR was removed, never a first render.)
func (s *store) setStatus(pr api.PR, status api.JobStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[pr.Number]
	if j == nil || !j.closedAt.IsZero() {
		return
	}
	j.pr = pr
	j.status = status
	j.errMsg = ""
	j.updated = s.now()
}

// setResult stores a successful render and marks the PR ready, returning the
// signals it computed (nil if the PR was concurrently closed and nothing was
// stored) so the caller can log them without recomputing.
func (s *store) setResult(number int, result api.DiffResult) *api.Signals {
	s.mu.Lock()
	j := s.jobs[number]
	if j == nil || !j.closedAt.IsZero() {
		s.mu.Unlock()
		return nil
	}
	r := result
	j.result = &r
	j.signals = computeSignals(&r)
	j.status = api.JobReady
	j.errMsg = ""
	j.refreshErr = ""
	j.lastFailMsg = "" // recovered: the next failure logs afresh
	j.updated = s.now()
	j.renderedAt = j.updated
	sig := j.signals
	rec := j.record()
	prev := j.savedDigest
	s.mu.Unlock()

	// Hash and persist outside the lock: contentDigest marshals the whole record
	// (multi-MB of rendered HTML), and holding s.mu across that stalls every
	// reader (the list/diff/summary handlers) and every mutator. The snapshot is
	// safe to read unlocked — j.result is replaced wholesale, never mutated in
	// place, and per-PR coalescing means no second setResult for this PR runs
	// concurrently.
	s.persistRecord(j, rec, prev)
	return sig
}

// persistRecord computes rec's content digest and, when it differs from prev,
// writes rec and commits the new digest as savedDigest — but only after the save
// succeeds. So a failed persist (a full or read-only volume) leaves savedDigest
// unchanged, and a later identical re-render retries the write rather than
// skipping it as "already on disk" (which would strand stale content that a
// restart then restores). The costly marshal runs off the store lock; the digest
// is committed under a brief re-lock.
// persistRecord takes the *job it is persisting (not just the number) so it can
// tell, after the off-lock save, whether that exact job is still the live one for
// its number — it may have been dropped (abandoned/pruned) or replaced by a fresh
// job (a reopen) meanwhile. Both digest commits are guarded on that identity, so a
// stale render can neither revive a removed PR's ETag nor clobber a replacement
// job's savedDigest with a hash whose file it then orphans.
func (s *store) persistRecord(j *job, rec persist.Record, prev uint64) {
	number := rec.PR.Number
	// Serialize the (multi-MB) result once here, off the lock, and reuse it for both
	// the content digest and the save — the two used to marshal the whole record
	// independently.
	var resultJSON json.RawMessage
	if rec.Result != nil {
		resultJSON, _ = json.Marshal(rec.Result) // DiffResult is plain data — always marshalable
	}
	d := contentDigest(rec, resultJSON)
	// Record the in-memory content hash for the ETag first, independent of whether
	// the save below succeeds — so a changed diff always revalidates (a fresh ETag)
	// even while persistence is failing on a full/read-only volume.
	s.mu.Lock()
	if s.jobs[number] == j {
		j.digest = d
	}
	s.mu.Unlock()

	if d == prev {
		return // unchanged: nothing to write, and savedDigest is already current
	}
	if err := s.save(rec, resultJSON); err != nil {
		return // leave savedDigest as-is so the next render retries the write
	}
	s.mu.Lock()
	if s.jobs[number] == j {
		j.savedDigest = d
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	// j was dropped or replaced while this save ran off the lock: the file just
	// written belongs to a job that is no longer live, and a restart would resurrect
	// it. Delete it — a replacement job persists its own render separately.
	s.del(number)
}

// computeSignals reduces a diff to its at-a-glance counts for the PR list.
func computeSignals(d *api.DiffResult) *api.Signals {
	return &api.Signals{
		Resources: len(d.Resources),
		Caution:   len(api.WarningsByLevel(d.Warnings, api.LevelCaution)),
		Blocking:  len(api.WarningsByLevel(d.Warnings, api.LevelBlocking)),
		Images:    len(d.Images),
		Failures:  len(d.Failures),
		Routine:   d.Routine,
	}
}

// failRender records a render failure. If the PR still has a previously rendered
// diff, that diff is kept and the failure is flagged via refreshErr instead — so
// a transient forge/git outage or a flaky source pull doesn't wipe a good render;
// the UI keeps showing it with a "couldn't refresh" marker. Only a PR that never
// rendered flips to the error state. It returns whether a prior diff was kept,
// and whether this failure message differs from the previous one — letting the
// caller log a new failure prominently but demote identical repeats. A PR frozen
// on the merged shelf is left untouched (see setStatus).
func (s *store) failRender(number int, msg string) (kept, changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[number]
	if j == nil || !j.closedAt.IsZero() {
		return false, false
	}
	changed = j.lastFailMsg != msg
	j.lastFailMsg = msg
	j.updated = s.now()
	j.renderedAt = j.updated
	if j.result != nil {
		// Keep result/signals; the job is ready on them again, whatever
		// pending/running status this attempt set.
		j.status = api.JobReady
		j.refreshErr = msg
		return true, changed
	}
	j.status = api.JobError
	j.errMsg = msg
	return false, changed
}

// get returns a snapshot of one PR's job, or false if unknown.
func (s *store) get(number int) (api.DiffEnvelope, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j := s.jobs[number]
	if j == nil {
		return api.DiffEnvelope{}, false
	}
	return api.DiffEnvelope{
		Status:       j.status,
		PR:           j.pr,
		Diff:         j.result,
		Error:        j.errMsg,
		RefreshError: j.refreshErr,
		Hidden:       j.hidden,
		Digest:       j.digest,
	}, true
}

// activeNumbers returns the PRs currently treated as open (not yet marked
// closed). The full refresh uses this to find PRs that have left the forge's
// open set so it can classify them (merged → kept and frozen, abandoned →
// removed).
func (s *store) activeNumbers() []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]int, 0, len(s.jobs))
	for n, j := range s.jobs {
		if j.closedAt.IsZero() {
			out = append(out, n)
		}
	}
	return out
}

// stalePRs returns the open PRs whose last render is older than their jittered
// staleness deadline, so the refresh loop can re-render them (the missed-webhook
// backstop). PRs still in their initial render and closed/merged PRs are
// excluded. The queue coalesces, so returning one that is mid-render is safe.
//
// The deadline is a cadence ± a deterministic per-PR jitter (see staleJitter):
// without it, the whole open set — all rendered together at startup — would go
// stale on the same tick and re-render as one synchronized batch (a thundering
// herd on the forge and CPU). Jitter spreads them across the window.
//
// The cadence is interval by default, but rerender (when positive) for a PR
// whose head SHA is unchanged since its last successful render: that re-render
// would reproduce an identical diff unless a mutable upstream source (a floating
// tag, :latest, a moving GitRepository ref) drifted at the same SHA, so it runs
// on the slower drift-catch cadence instead of re-running the full pipeline every
// interval. A head-SHA change (caught by the list poll), a failed last render, or
// a never-succeeded PR all stay on the base interval; rerender<=0 disables the
// memo entirely (everything on interval).
func (s *store) stalePRs(now time.Time, interval, rerender time.Duration) []api.PR {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []api.PR
	for _, j := range s.jobs {
		if j.hidden || !j.closedAt.IsZero() || j.renderedAt.IsZero() {
			continue
		}
		due := interval
		if rerender > 0 && j.refreshErr == "" && j.result != nil && j.result.HeadSHA == j.pr.HeadSHA {
			due = rerender // unchanged head, clean last render: only mutable-source drift could change it
		}
		if now.Sub(j.renderedAt) >= due+staleJitter(j.pr.Number, due) {
			out = append(out, j.pr)
		}
	}
	return out
}

// staleJitter returns a deterministic per-PR offset in [-interval/4, +interval/4)
// added to the staleness deadline. Deterministic (a 64-bit Fibonacci hash of the
// PR number) so a PR's cadence is stable rather than oscillating, and symmetric
// so the average refresh period stays ≈ interval while PRs rendered together are
// pulled apart in time.
func staleJitter(prNumber int, interval time.Duration) time.Duration {
	spread := int64(interval / 2)
	if spread <= 0 {
		return 0
	}
	h := uint64(prNumber) * 11400714819323198485 // 2^64 / golden ratio
	return time.Duration(int64(h%uint64(spread)) - spread/2)
}

// sweepingRenderedMin is the number of parents a render rendered (see
// DiffResult.RenderedParents) at or above which the PR's next render is
// classified sweeping and serialized by the queue. Render memory scales with
// the parents rendered, not with the parents whose output changed: a PR that
// edits every app's Kustomization re-renders every app while all of its
// changes can sit under one parent. A one-app change renders a few parents;
// a Flux distribution/operator bump can render every app in the repo. The
// threshold trades only latency, never correctness: a big-but-not-repo-wide
// render classified sweeping merely waits for the token, so it errs low
// rather than high.
const sweepingRenderedMin = 10

// renderInterruptedMax is how many renders of one head in a row a process exit
// may cut short before the queue stops rendering that head. A render too big
// for the pod on its own dies whether or not it is serialized, so without a
// limit it would take the pod down on every retry. Every render in flight when
// the process exits counts, but a retry renders alone (see queue.run), so only
// a head's first interruption can be one it shared. A new commit, a forced
// re-render (see retryInterrupted) or a graceful restart (see loadFrom)
// retries it.
const renderInterruptedMax = 3

// sweeping classifies pr's next render. A PR one of whose renders a process
// exit cut short is sweeping, so its retry, or a new head of it, doesn't
// overlap another sweeping render. That includes a head at
// renderInterruptedMax, which the queue fails without rendering: the run is
// classified once, and a forced re-render or a newer head coalesced into it
// can still render in it. Otherwise the render is classified by how many
// parents its last stored one rendered (DiffResult.RenderedParents). A PR with
// no stored result (never rendered, or never successfully) reads as routine:
// its cost is unknown until rendered once. Results and the render ledger are
// persisted and restored at startup, so the classification survives a restart
// — including one where the previous batch of sweeping renders OOMed the
// process. Matches the queue's sweepFunc.
func (s *store) sweeping(pr api.PR) bool {
	if n, otherHead := s.interruptions(pr); otherHead || n > 0 {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	j := s.jobs[pr.Number]
	if j == nil || j.result == nil {
		return false
	}
	return j.result.RenderedParents >= sweepingRenderedMin
}

// markClosed freezes a PR as merged: it keeps its last rendered diff but stamps
// the close time so it moves to the "recently merged" shelf and stops being
// re-enqueued. The first close time wins (idempotent under concurrent
// refreshes); unknown PRs are ignored.
func (s *store) markClosed(number int, when time.Time) {
	s.mu.Lock()
	j := s.jobs[number]
	if j == nil || !j.closedAt.IsZero() {
		s.mu.Unlock()
		return
	}
	j.closedAt = when
	j.pr.State = "merged"
	j.pr.Open = false
	j.pr.Merged = true
	j.updated = when
	rec := j.record()
	prev := j.savedDigest
	s.mu.Unlock()

	s.forgetRenders(number)
	// Re-record with the merge stamp so the shelf survives a restart — off the
	// lock; the merge always changes the content, so this writes.
	s.persistRecord(j, rec, prev)
}

// remove drops a PR from the store entirely (used for abandoned PRs and by
// retention pruning). A render still in flight for it is harmless — its
// setResult/setStatus find no job and no-op.
func (s *store) remove(number int) {
	s.mu.Lock()
	delete(s.jobs, number)
	s.mu.Unlock()

	s.forgetRenders(number)
	s.del(number)
}

// pruneClosed enforces the retention bounds on the merged shelf and returns the
// pruned PR numbers. A merged PR is dropped when it is older than maxAge OR
// beyond the maxCount most-recent (by close time) — whichever bites first. A
// non-positive bound disables that dimension. Open PRs are never touched.
func (s *store) pruneClosed(now time.Time, maxAge time.Duration, maxCount int) []int {
	s.mu.Lock()
	closed := make([]*job, 0, len(s.jobs))
	for _, j := range s.jobs {
		if !j.closedAt.IsZero() {
			closed = append(closed, j)
		}
	}
	slices.SortFunc(closed, func(a, b *job) int { return b.closedAt.Compare(a.closedAt) }) // newest first

	var removed []int
	for i, j := range closed {
		tooOld := maxAge > 0 && now.Sub(j.closedAt) > maxAge
		overCap := maxCount > 0 && i >= maxCount
		if tooOld || overCap {
			delete(s.jobs, j.pr.Number)
			removed = append(removed, j.pr.Number)
		}
	}
	s.mu.Unlock()

	for _, n := range removed {
		s.forgetRenders(n)
		s.del(n) // evict the pruned PRs from disk too
	}
	return removed
}

// list returns every known PR with its job status, newest PR number first.
func (s *store) list() []api.PRStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]api.PRStatus, 0, len(s.jobs))
	for _, j := range s.jobs {
		var closedAt *time.Time
		if !j.closedAt.IsZero() {
			c := j.closedAt
			closedAt = &c
		}
		out = append(out, api.PRStatus{
			PR: j.pr, Status: j.status, Error: j.errMsg, RefreshError: j.refreshErr,
			UpdatedAt: j.updated, ClosedAt: closedAt, Signals: j.signals, Checks: j.checks, Hidden: j.hidden,
		})
	}
	slices.SortFunc(out, func(a, b api.PRStatus) int { return cmp.Compare(b.Number, a.Number) }) // newest first
	return out
}
