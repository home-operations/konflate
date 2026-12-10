package engine

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/home-operations/flate/pkg/manifest"
	"github.com/home-operations/flate/pkg/orchestrator"

	"github.com/home-operations/konflate/internal/api"
)

// selectPair runs flate's paired base/head selection, the projection flate
// diff consumes, and records each side's Objects, Statuses and Unavailable
// evidence. Remaining is flate's non-resource error set: advisory errors no
// resource failure explains (see incompleteRenders). Only a selection flate
// could not make at all is an error. The roots are every Runnable kind, flate
// diff's own set, so a ResourceSet or ArtifactGenerator producer can be
// unavailable too; consumers that need only Kustomizations and HelmReleases
// filter the Objects (see fluxObjects).
func selectPair(run *orchestrator.Run, base, head *side) (remaining, err error) {
	// clusterIDs has confirmed the runs cover one cluster.
	cluster := run.Results[0].ID.Cluster
	ids := []manifest.TreeID{{Cluster: cluster, Side: manifest.TreeBase}, {Cluster: cluster, Side: manifest.TreeHead}}
	var roots []manifest.NamedResource
	for info := range manifest.Kinds() {
		if info.Runnable {
			roots = append(roots, manifest.NamedResource{Group: info.Group, Kind: info.Kind})
		}
	}
	selected, projection := run.Select(ids, roots, nil)
	if len(selected) != 2 {
		return nil, fmt.Errorf("select the base/head pair: %w", projection.Selected)
	}
	for i, s := range []*side{base, head} {
		s.objects, s.statuses, s.unavailable = selected[i].Objects, selected[i].Statuses, selected[i].Unavailable
	}
	return projection.Remaining, nil
}

// diffFailures is the diff's failure list: renderFailures from both sides'
// Result.Failed, then a RenderIncomplete entry for each render flate could not
// finish (see incompleteRenders).
func diffFailures(adviseErr, remaining error, base, head side) []api.RenderFailure {
	failures := renderFailures(base.failed, head.failed)
	for _, r := range incompleteRenders(adviseErr, remaining, base, head) {
		failures = append(failures, r.failure())
	}
	return failures
}

// incompleteConsequence closes every RenderIncomplete message.
const incompleteConsequence = "the diff can miss changes or show changes that are not real"

// incompleteRender is an error, naming no resource, with which flate could not
// finish a side's render.
type incompleteRender struct {
	where api.FailureSide // "" when the text names no side
	text  string
}

// failure is the RenderIncomplete entry reporting r. Its Side stays empty (the
// Message names the side when flate's error does).
func (r incompleteRender) failure() api.RenderFailure {
	msg := fmt.Sprintf("render: %s (flate could not finish a side's render; %s)", r.text, incompleteConsequence)
	if r.where != "" {
		msg = fmt.Sprintf("%s side: %s (flate could not finish this side's render; %s)", r.where, r.text, incompleteConsequence)
	}
	return api.RenderFailure{Parent: api.RenderIncomplete, Message: msg}
}

// incompleteRenders returns, sorted by their failure's Message, the errors,
// naming no resource, with which flate could not finish a side's render: a
// scheduler that did not converge, an entry, construction or panic error.
// flate keeps those in ProjectionErrors.Remaining (resource failures are
// pruned from it and reported through Result.Failed), so they never duplicate
// renderFailures. A side whose Rendered.Err is set while its Failed is empty
// is reported too, in case Remaining missed it. Such a side's output can lack
// anything still queued, so the diff is not trustworthy. When neither gave
// anything and no resource failed on either side, the advisory error's own
// leaves are reported; so a non-nil advisory error always yields a failure of
// some kind, though a leaf only it carries is not listed once a resource
// failure exists.
func incompleteRenders(adviseErr, remaining error, base, head side) []incompleteRender {
	var found []incompleteRender
	add := func(e incompleteRender) {
		if !slices.Contains(found, e) {
			found = append(found, e)
		}
	}
	for _, leaf := range errorLeaves(remaining) {
		if text := leaf.Error(); text != bothSnapshotsFailed {
			where, rest := snapshotSide(text)
			add(incompleteRender{where, rest})
		}
	}
	for _, s := range []struct {
		where api.FailureSide
		side  side
	}{{api.SideBase, base}, {api.SideHead, head}} {
		// A FailuresError implies a non-empty Failed (flate appends it only for
		// failed resources), so this cannot re-report a resource failure.
		if s.side.err == nil || len(s.side.failed) > 0 ||
			slices.ContainsFunc(found, func(e incompleteRender) bool { return e.where == s.where }) {
			continue
		}
		_, text := snapshotSide(s.side.err.Error())
		if i := slices.Index(found, incompleteRender{"", text}); i >= 0 {
			found[i].where = s.where
			continue
		}
		add(incompleteRender{s.where, text})
	}
	if len(found) == 0 && len(base.failed) == 0 && len(head.failed) == 0 {
		for _, leaf := range errorLeaves(adviseErr) {
			where, rest := snapshotSide(leaf.Error())
			add(incompleteRender{where, rest})
		}
	}
	slices.SortFunc(found, func(a, b incompleteRender) int { return cmp.Compare(a.failure().Message, b.failure().Message) })
	return found
}

// bothSnapshotsFailed is the header flate joins ahead of the two per-side
// errors when both sides failed; it carries nothing of its own.
const bothSnapshotsFailed = "both snapshots had reconcile failures"

// errorLeaves flattens err's joins (Unwrap() []error), at any depth, into
// their members; a wrapped error stays one leaf, since its text carries the
// side prefix.
func errorLeaves(err error) []error {
	if err == nil {
		return nil
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}
	var out []error
	for _, child := range joined.Unwrap() {
		out = append(out, errorLeaves(child)...)
	}
	return out
}

// snapshotSide reads the comparison side off a flate error text — "orig
// snapshot: " is the base, "current snapshot: " the head, optionally behind a
// "cluster <id> " attribution — and returns the text without those prefixes.
// A text without a side prefix is returned whole, with no side.
func snapshotSide(text string) (api.FailureSide, string) {
	rest := text
	if afterCluster, ok := strings.CutPrefix(rest, "cluster "); ok {
		if _, afterID, ok := strings.Cut(afterCluster, " "); ok {
			rest = afterID
		}
	}
	if s, ok := strings.CutPrefix(rest, "orig snapshot: "); ok {
		return api.SideBase, s
	}
	if s, ok := strings.CutPrefix(rest, "current snapshot: "); ok {
		return api.SideHead, s
	}
	return "", text
}

// withheldParent records why a parent's changes are left out of the diff.
type withheldParent struct {
	cause manifest.NamedResource  // the failed/blocked/suspended/skipped parent it sits under (itself for a root)
	info  orchestrator.StatusInfo // cause's status where it is unavailable (head's when both)
	side  api.FailureSide         // where cause is unavailable: base, head or both
}

// withheldParents returns the parents whose output one side could not
// produce, keyed by parent. It covers two groups. (1) Every parent flate
// marks unavailable on a side (paired Selection.Unavailable: failed, blocked,
// skipped or suspended there, or a product of one) or that failed there
// (Result.Failed). (2) Every parent that has output on one side only and
// whose producer chain on that side (the producer tree, climbed to the root)
// reaches one of those; flate's Unavailable covers only the producers its
// selection considered, which can be just a root's direct products. Nothing
// else is withheld: a parent present on both sides is never withheld for an
// ancestor, and neither is one missing on a side whose producer chain
// rendered there, which is a genuine addition or removal. That holds on a side
// whose render flate could not finish too: its statuses cannot tell a parent
// that never ran from one the PR adds or removes, so the diff shows both and
// the side's RenderIncomplete failure fails the check. A parent's cause is the
// topmost unavailable parent on its chain, so a root's products and
// descendants fold into it; when a parent is withheld through both sides, the
// head's cause wins.
func withheldParents(base, head side) map[manifest.NamedResource]withheldParent {
	out := map[manifest.NamedResource]withheldParent{}
	for _, pass := range []struct {
		where api.FailureSide
		x, y  side // x is the side that could not render, y the other one
	}{{api.SideBase, base, head}, {api.SideHead, head, base}} {
		bad := unavailableOn(pass.x)
		candidates := maps.Clone(bad)
		for p := range pass.y.manifests {
			if _, ok := pass.x.manifests[p]; !ok {
				candidates[p] = orchestrator.StatusInfo{}
			}
		}
		for p := range candidates {
			cause, ok := withholdingCause(p, bad, pass.x, pass.y)
			if !ok {
				continue
			}
			w := withheldParent{cause: cause, info: bad[cause], side: pass.where}
			if prev, seen := out[p]; seen && prev.cause == cause {
				w.side = api.SideBoth
			}
			out[p] = w
		}
	}
	return out
}

// unavailableOn is a side's unavailable parents: paired Unavailable plus raw
// Failed, whose message (the raw one) wins for a parent in both.
func unavailableOn(s side) map[manifest.NamedResource]orchestrator.StatusInfo {
	out := make(map[manifest.NamedResource]orchestrator.StatusInfo, len(s.unavailable)+len(s.failed))
	maps.Copy(out, s.unavailable)
	maps.Copy(out, s.failed)
	return out
}

// withholdingCause climbs p's producer chain — the other side's producer
// tree, which is the one that rendered p's output, falling back to x's — and
// returns the topmost ancestor that is unavailable on x, else p itself when p
// is. ok is false when nothing on the chain is unavailable. A visited set ends
// the walk on a cycle. No member of a producer cycle (flate's entry chain is
// one) is above the others, so an unavailable p whose climb returns to it is
// its own cause; that keeps each such member disclosable (see
// withheldWarnings).
func withholdingCause(p manifest.NamedResource, bad map[manifest.NamedResource]orchestrator.StatusInfo, x, y side) (
	cause manifest.NamedResource, ok bool,
) {
	_, self := bad[p]
	cause, ok = p, self
	visited := map[manifest.NamedResource]bool{p: true}
	for at := p; ; {
		up, has := y.producer[at]
		if !has {
			up, has = x.producer[at]
		}
		if !has {
			return cause, ok
		}
		if visited[up] {
			if up == p && self {
				return p, true
			}
			return cause, ok
		}
		visited[up] = true
		if _, isBad := bad[up]; isBad {
			cause, ok = up, true
		}
		at = up
	}
}

// unchangedParents returns the parents with output on one side only that the
// other side's paired selection reports Unchanged: flate rendered them on the
// one side only as a prerequisite of something the PR changed (a dependsOn
// target, say), and unchanged inputs render equal output, so their batches
// pair as nothing rather than as wholesale additions or removals. They hide no
// change, so they are neither counted nor disclosed.
func unchangedParents(base, head side) map[manifest.NamedResource]struct{} {
	out := map[manifest.NamedResource]struct{}{}
	for _, pass := range [...]struct{ x, y side }{{base, head}, {head, base}} {
		for p := range pass.y.manifests {
			if _, ok := pass.x.manifests[p]; !ok && pass.x.statuses[p].Outcome == orchestrator.OutcomeUnchanged {
				out[p] = struct{}{}
			}
		}
	}
	return out
}

// dropParents returns manifests without the batches of the withheld and the
// unchanged parents; flate drops an unavailable producer's batches on both
// sides (its diff's suppression), so a parent that failed on one side reads as
// neither added nor removed.
func dropParents(
	manifests map[manifest.NamedResource][]map[string]any,
	withheld map[manifest.NamedResource]withheldParent,
	unchanged map[manifest.NamedResource]struct{},
) map[manifest.NamedResource][]map[string]any {
	out := make(map[manifest.NamedResource][]map[string]any, len(manifests))
	for p, docs := range manifests {
		_, w := withheld[p]
		_, u := unchanged[p]
		if !w && !u {
			out[p] = docs
		}
	}
	return out
}

// withheldCount is DiffResult.Withheld: the withheld parents that had output
// on either side, minus those already listed in failures (matched by label)
// and the unchanged ones, which hide nothing.
func withheldCount(
	withheld map[manifest.NamedResource]withheldParent, unchanged map[manifest.NamedResource]struct{},
	base, head side, failures []api.RenderFailure,
) int {
	listed := failureLabels(failures)
	n := 0
	for p := range withheld {
		if _, same := unchanged[p]; !same && hasOutput(p, base, head) && !listed[parentLabel(p)] {
			n++
		}
	}
	return n
}

// renderedParents is DiffResult.RenderedParents: on the side that rendered more,
// the producing parents with an output batch plus the ones that failed. A
// failed parent still cost its render; a blocked one never ran, and a failed
// source is not a parent.
func renderedParents(base, head side) int {
	ran := func(s side) int {
		parents := make(map[manifest.NamedResource]struct{}, len(s.manifests)+len(s.failed))
		for p := range s.manifests {
			if p != (manifest.NamedResource{}) {
				parents[p] = struct{}{}
			}
		}
		for p, info := range s.failed {
			if info.Outcome == orchestrator.OutcomeFailed && p.KindInfo().Parent {
				parents[p] = struct{}{}
			}
		}
		return len(parents)
	}
	return max(ran(base), ran(head))
}

// withheldWarnings discloses each withheld root (cause == itself) that no
// RenderFailure already explains, typically a parent suspended or skipped on
// a side, as one caution ("diff-withheld"). A root is disclosed when it is a
// Kustomization/HelmRelease (even with no output, as flate discloses a
// suspension) or withheld any output, unless it only repeats the status of a
// root above it (see explainedRoots). A caution's app count covers the
// parents under its root, the roots it explains and theirs included; the
// unchanged parents hide nothing and are not counted.
func withheldWarnings(
	withheld map[manifest.NamedResource]withheldParent, unchanged map[manifest.NamedResource]struct{},
	base, head side, failures []api.RenderFailure,
) []api.Warning {
	listed := failureLabels(failures)
	explainedBy := explainedRoots(withheld, listed, base, head)
	under := map[manifest.NamedResource]int{}
	for p, w := range withheld {
		if _, same := unchanged[p]; same || !hasOutput(p, base, head) {
			continue
		}
		root := w.cause
		if by, ok := explainedBy[root]; ok {
			root = by
		}
		if root != p {
			under[root]++
		}
	}
	var out []api.Warning
	for p, w := range withheld {
		if _, explained := explainedBy[p]; w.cause != p || explained || listed[parentLabel(p)] {
			continue
		}
		docs := max(len(base.manifests[p]), len(head.manifests[p]))
		if !isFluxParent(p) && docs == 0 && under[p] == 0 {
			continue
		}
		out = append(out, api.Warning{
			Level:    api.LevelCaution,
			Rule:     "diff-withheld",
			Resource: parentLabel(p),
			Detail:   withheldDetail(w, docs, under[p]),
		})
	}
	sortByResource(out)
	return out
}

// explainedRoots maps each withheld root that failures do not list to the
// root that explains it, if any. flate gives a producer's products the
// producer's own status in Unavailable. Off a producer cycle the climb folds
// them into that producer, but on one (see withholdingCause) such a product is
// a root of its own that only repeats its producer. So a root whose producer
// is a root with the same outcome and message is explained by the first root
// up that chain of copies that failures list or that copies nobody; on a cycle
// of copies with neither, the member that sorts first stands for the rest.
func explainedRoots(
	withheld map[manifest.NamedResource]withheldParent, listed map[string]bool, base, head side,
) map[manifest.NamedResource]manifest.NamedResource {
	out := map[manifest.NamedResource]manifest.NamedResource{}
	for p, w := range withheld {
		if w.cause != p || listed[parentLabel(p)] {
			continue
		}
		chain := []manifest.NamedResource{p}
		for at := p; ; {
			q, copied := copiedFrom(at, withheld, base, head)
			if !copied {
				if at != p {
					out[p] = at
				}
				break
			}
			if listed[parentLabel(q)] {
				out[p] = q
				break
			}
			if i := slices.Index(chain, q); i >= 0 {
				if first := slices.MinFunc(chain[i:], manifest.NamedResource.Compare); first != p {
					out[p] = first
				}
				break
			}
			chain = append(chain, q)
			at = q
		}
	}
	return out
}

// copiedFrom returns p's producer, from the producer tree of the side that
// rendered p, else of the side that could not (as withholdingCause climbs),
// and whether it is a withheld root on p's side whose outcome and message p
// repeats. flate copies a status only within one side, so a match across
// sides (a suspension the PR moves from a producer to its product) is no copy.
func copiedFrom(
	p manifest.NamedResource, withheld map[manifest.NamedResource]withheldParent, base, head side,
) (manifest.NamedResource, bool) {
	w := withheld[p]
	x, y := head, base
	if w.side == api.SideBase {
		x, y = base, head
	}
	q, ok := y.producer[p]
	if !ok {
		q, ok = x.producer[p]
	}
	up, withheldToo := withheld[q]
	sameSide := up.side == w.side || up.side == api.SideBoth || w.side == api.SideBoth
	return q, ok && withheldToo && up.cause == q && sameSide &&
		up.info.Outcome == w.info.Outcome && up.info.Message == w.info.Message
}

// withheldDetail words a diff-withheld caution: "<outcome> on <side>
// (<message>); its N rendered resources and M apps under it are left out of
// the diff", each count only when non-zero.
func withheldDetail(w withheldParent, docs, apps int) string {
	outcome := strings.ToLower(string(w.info.Outcome))
	if outcome == "" {
		outcome = "unavailable"
	}
	where := string(w.side)
	if w.side == api.SideBoth {
		where = "base and head"
	}
	d := outcome + " on " + where
	if msg := w.info.Message; msg != "" && !strings.EqualFold(msg, outcome) {
		d += " (" + msg + ")"
	}
	resources := fmt.Sprintf("its %d rendered %s", docs, plural(docs, "resource", "resources"))
	under := fmt.Sprintf("%d %s under it", apps, plural(apps, "app", "apps"))
	switch {
	case docs > 0 && apps > 0:
		return fmt.Sprintf("%s; %s and %s are left out of the diff", d, resources, under)
	case docs > 0:
		return fmt.Sprintf("%s; %s %s left out of the diff", d, resources, plural(docs, "is", "are"))
	case apps > 0:
		return fmt.Sprintf("%s; the %s %s left out of the diff", d, under, plural(apps, "is", "are"))
	}
	return d + "; its changes are left out of the diff"
}

// removedParents returns the parents this PR removes: rendered on base (a
// batch parent, or a Runnable document a base batch emitted), absent from
// every head evidence set (head batches and emitted documents, the paired head
// Objects — which list even unchanged Kustomizations, catalog-only — head
// Failed, head Unavailable, and the parents withheld for something on head),
// and provably gone. A parent is provably gone when the parent that emitted it
// on base rendered on head without emitting it (see renderedOn), or is itself
// removed. A parent withheld only for a base failure still counts: the PR can
// remove an object that fails on base. A parent with no known base producer,
// such as one declared at the cluster entry with no entry batch, counts only
// if it is a Kustomization, because the head's Objects list every
// Kustomization the cluster still references. Anything flate could not render
// on head is unknown, not removed. flate's internal entry Kustomization and
// bootstrap source (ReportHidden) are never a removal: nothing can depend on
// them.
func removedParents(
	base, head side, withheld map[manifest.NamedResource]withheldParent,
) map[manifest.NamedResource]struct{} {
	onHead := map[manifest.NamedResource]bool{}
	addKeys(onHead, head.manifests)
	addKeys(onHead, head.producer)
	addKeys(onHead, head.failed)
	addKeys(onHead, head.unavailable)
	for p, w := range withheld {
		if w.side != api.SideBase {
			onHead[p] = true
		}
	}
	for _, obj := range head.objects {
		onHead[obj.Named()] = true
	}

	memo := map[manifest.NamedResource]bool{}
	var gone func(p manifest.NamedResource) bool
	gone = func(p manifest.NamedResource) bool {
		if v, ok := memo[p]; ok {
			return v
		}
		memo[p] = false // a parent on a producer cycle is not proven removed
		if onHead[p] || p == (manifest.NamedResource{}) || p.ReportHidden() {
			return false
		}
		var v bool
		if producer, ok := base.producer[p]; ok {
			v = renderedOn(head, producer) || gone(producer)
		} else {
			v = p.Group == manifest.FluxKustomizeDomain && p.Kind == manifest.KindKustomization
		}
		memo[p] = v
		return v
	}
	out := map[manifest.NamedResource]struct{}{}
	for _, p := range slices.Concat(slices.Collect(maps.Keys(base.manifests)), slices.Collect(maps.Keys(base.producer))) {
		if gone(p) {
			out[p] = struct{}{}
		}
	}
	return out
}

// renderedOn reports whether p rendered on s. flate omits an empty batch, so a
// parent that rendered to nothing has none; on a side that finished, its
// Passed status shows it rendered. On a side flate could not finish, a
// Kustomization still queued reports Passed too, so there only a batch counts.
func renderedOn(s side, p manifest.NamedResource) bool {
	if _, ok := s.manifests[p]; ok {
		return true
	}
	return !s.unfinished && s.statuses[p].Outcome == orchestrator.OutcomePassed
}

// markUnfinished flags each side flate could not finish; an error that names
// no side could be either's, so it flags both.
func markUnfinished(incomplete []incompleteRender, base, head *side) {
	for _, r := range incomplete {
		switch r.where {
		case api.SideBase:
			base.unfinished = true
		case api.SideHead:
			head.unfinished = true
		default:
			base.unfinished, head.unfinished = true, true
		}
	}
}

// fluxObjects keeps the Kustomizations and HelmReleases of a selection's
// Objects. Under changed-only rendering those are every Kustomization the
// cluster references but only the HelmReleases flate rendered, so a graph
// built from them lacks an unchanged HelmRelease's dependsOn.
func fluxObjects(objects []manifest.BaseManifest) []manifest.BaseManifest {
	out := make([]manifest.BaseManifest, 0, len(objects))
	for _, obj := range objects {
		switch obj.(type) {
		case *manifest.Kustomization, *manifest.HelmRelease:
			out = append(out, obj)
		}
	}
	return out
}

// appendEngineWarnings adds the engine-derived cautions to a rendered result.
// diff.Render decided Routine before they existed, and a routine PR has no
// warnings, so any appended caution clears it.
func appendEngineWarnings(result *api.DiffResult, groups ...[]api.Warning) {
	for _, g := range groups {
		if len(g) > 0 {
			result.Warnings = append(result.Warnings, g...)
			result.Routine = false
		}
	}
}

func failureLabels(failures []api.RenderFailure) map[string]bool {
	out := make(map[string]bool, len(failures))
	for _, f := range failures {
		out[f.Parent] = true
	}
	return out
}

func hasOutput(p manifest.NamedResource, base, head side) bool {
	return len(base.manifests[p]) > 0 || len(head.manifests[p]) > 0
}

func isFluxParent(p manifest.NamedResource) bool {
	return (p.Group == manifest.FluxKustomizeDomain && p.Kind == manifest.KindKustomization) ||
		(p.Group == manifest.HelmReleaseDomain && p.Kind == manifest.KindHelmRelease)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func addKeys[V any](set map[manifest.NamedResource]bool, m map[manifest.NamedResource]V) {
	for id := range m {
		set[id] = true
	}
}
