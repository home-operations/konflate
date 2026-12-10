package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/home-operations/flate/pkg/manifest"
	"github.com/home-operations/flate/pkg/orchestrator"

	"github.com/home-operations/konflate/internal/api"
)

func ksID(ns, name string) manifest.NamedResource {
	return manifest.NamedResource{Group: manifest.FluxKustomizeDomain, Kind: manifest.KindKustomization, Namespace: ns, Name: name}
}

func hrID(ns, name string) manifest.NamedResource {
	return manifest.NamedResource{Group: manifest.HelmReleaseDomain, Kind: manifest.KindHelmRelease, Namespace: ns, Name: name}
}

// entryID is flate's internal entry Kustomization (see entryParent).
var entryID = manifest.NamedResource{Group: manifest.FluxKustomizeDomain, Kind: manifest.KindKustomization, Namespace: "\x00", Name: "root"}

// batches builds a side's manifests from parent → document count.
func batches(counts map[manifest.NamedResource]int) map[manifest.NamedResource][]map[string]any {
	out := make(map[manifest.NamedResource][]map[string]any, len(counts))
	for p, n := range counts {
		for i := range n {
			out[p] = append(out[p], res("ConfigMap", "default", fmt.Sprintf("%s-%d", p.Name, i), nil))
		}
	}
	return out
}

// statuses gives every id the same outcome, with flate's message for it.
func statuses(outcome orchestrator.Outcome, ids ...manifest.NamedResource) map[manifest.NamedResource]orchestrator.StatusInfo {
	out := make(map[manifest.NamedResource]orchestrator.StatusInfo, len(ids))
	for _, id := range ids {
		out[id] = orchestrator.StatusInfo{Outcome: outcome, Message: "msg " + string(outcome)}
	}
	return out
}

func union(ms ...map[manifest.NamedResource]orchestrator.StatusInfo) map[manifest.NamedResource]orchestrator.StatusInfo {
	out := map[manifest.NamedResource]orchestrator.StatusInfo{}
	for _, m := range ms {
		maps.Copy(out, m)
	}
	return out
}

// ksObject parses a Kustomization the way a selection's Objects carry it.
func ksObject(t *testing.T, id manifest.NamedResource) manifest.BaseManifest {
	t.Helper()
	parsed, err := manifest.ParseDoc(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata":   map[string]any{"name": id.Name, "namespace": id.Namespace},
		"spec": map[string]any{
			"interval": "1h", "path": "./" + id.Name,
			"sourceRef": map[string]any{"kind": "GitRepository", "name": "flux-system"},
		},
	}, manifest.ParseDocOptions{})
	if err != nil {
		t.Fatalf("ParseDoc: %v", err)
	}
	return parsed.Object
}

func TestIncompleteRenders(t *testing.T) {
	t.Parallel()
	const stuck = "schedule: Kustomization.kustomize.toolkit.fluxcd.io/llm/hermes exceeded 32 redispatches; reconcile did not converge"
	headErr := errors.New("cluster . current snapshot: " + stuck)
	failed := statuses(orchestrator.OutcomeFailed, hrID("media", "plex"))
	sided := func(where, text string) string {
		return where + " side: " + text + " (flate could not finish this side's render; the diff can miss changes or show changes that are not real)"
	}
	sideless := func(text string) string {
		return "render: " + text + " (flate could not finish a side's render; the diff can miss changes or show changes that are not real)"
	}

	cases := []struct {
		name                 string
		adviseErr, remaining error
		base, head           side
		want                 []string // messages
	}{
		{name: "clean render", want: nil},
		{
			name:      "head non-convergence in Remaining",
			adviseErr: headErr, remaining: fmt.Errorf("current snapshot: %w", errors.New(stuck)),
			head: side{err: headErr},
			want: []string{sided("head", stuck)},
		},
		{
			name:      "both sides joined, header skipped",
			adviseErr: errors.Join(errors.New("cluster . orig snapshot: entry: boom"), headErr),
			remaining: errors.Join(
				errors.New(bothSnapshotsFailed),
				fmt.Errorf("orig snapshot: %w", errors.New("entry: boom")),
				fmt.Errorf("current snapshot: %w", errors.New(stuck)),
			),
			want: []string{sided("base", "entry: boom"), sided("head", stuck)},
		},
		{
			name:      "cluster-attributed form",
			remaining: errors.Join(errors.New("cluster . current snapshot: " + stuck)),
			want:      []string{sided("head", stuck)},
		},
		{
			name:      "unprefixed form names no side",
			remaining: errors.New("construct: boom"),
			want:      []string{sideless("construct: boom")},
		},
		{
			name:      "fallback: a side's err with nothing failed",
			adviseErr: headErr, head: side{err: headErr},
			want: []string{sided("head", stuck)},
		},
		{
			// A FailuresError is explained by Result.Failed.
			name:      "fallback suppressed when the side has resource failures",
			adviseErr: headErr, head: side{err: headErr, failed: failed},
			want: nil,
		},
		{
			name:      "no duplicate when Remaining already covers the side",
			adviseErr: headErr, remaining: fmt.Errorf("current snapshot: %w", errors.New(stuck)),
			head: side{err: headErr},
			want: []string{sided("head", stuck)},
		},
		{
			name:      "fallback names the side of an unattributed Remaining entry",
			adviseErr: headErr, remaining: errors.New(stuck),
			head: side{err: headErr},
			want: []string{sided("head", stuck)},
		},
		{
			name:      "last resort: an advisory err no side carries",
			adviseErr: errors.New("close the source cache: boom"),
			want:      []string{sideless("close the source cache: boom")},
		},
		{
			name:      "last resort suppressed by resource failures",
			adviseErr: errors.New("reconcile completed with 1 failure(s)"),
			base:      side{failed: failed},
			want:      nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var msgs []string
			for _, r := range incompleteRenders(tc.adviseErr, tc.remaining, tc.base, tc.head) {
				f := r.failure()
				if f.Parent != api.RenderIncomplete || f.Side != "" {
					t.Errorf("entry %+v: want Parent %q and an empty Side", f, api.RenderIncomplete)
				}
				msgs = append(msgs, f.Message)
			}
			if !slices.Equal(msgs, tc.want) {
				t.Errorf("messages = %q, want %q", msgs, tc.want)
			}
		})
	}
}

// failuresError stands in for flate's FailuresError, the advisory error a side
// carries for its resource failures.
type failuresError struct{ msg string }

func (e *failuresError) Error() string { return e.msg }

// TestDiffFailures feeds the advisory error in the shape RenderTrees returns it
// (a join of one cluster-attributed error per side) with a resource failure on
// base, which Result.Failed lists, and a non-resource one on head.
func TestDiffFailures(t *testing.T) {
	t.Parallel()
	const stuck = "schedule: Kustomization.kustomize.toolkit.fluxcd.io/llm/hermes exceeded 32 redispatches; reconcile did not converge"
	plex := hrID("media", "plex")
	resourceErr := fmt.Errorf("cluster . orig snapshot: %w",
		&failuresError{"reconcile completed with 1 failure(s):\n  HelmRelease media/plex: values schema"})
	stuckErr := fmt.Errorf("cluster . current snapshot: %w", errors.New(stuck))
	plexFailed := api.RenderFailure{Parent: "HelmRelease media/plex", Message: "msg Failed", Side: api.SideBase}
	headStuck := api.RenderFailure{
		Parent:  api.RenderIncomplete,
		Message: "head side: " + stuck + " (flate could not finish this side's render; the diff can miss changes or show changes that are not real)",
	}

	cases := []struct {
		name                 string
		adviseErr, remaining error
		headErr              error
		want                 []api.RenderFailure
	}{
		{
			// flate prunes the FailuresError from Remaining and strips the
			// attribution of what is left.
			name:      "Remaining carries the non-resource error",
			adviseErr: errors.Join(resourceErr, stuckErr), remaining: fmt.Errorf("current snapshot: %w", errors.New(stuck)),
			headErr: stuckErr,
			want:    []api.RenderFailure{plexFailed, headStuck},
		},
		{
			name:      "head's Rendered.Err when Remaining is empty",
			adviseErr: errors.Join(resourceErr, stuckErr),
			headErr:   stuckErr,
			want:      []api.RenderFailure{plexFailed, headStuck},
		},
		{
			// A side can carry both: flate prunes only the FailuresError node.
			name:      "base has a non-resource error next to its resource failure",
			adviseErr: errors.Join(fmt.Errorf("cluster . orig snapshot: %w", errors.Join(resourceErr, errors.New("entry: boom"))), stuckErr),
			remaining: errors.Join(
				errors.New(bothSnapshotsFailed),
				fmt.Errorf("orig snapshot: %w", errors.New("entry: boom")),
				fmt.Errorf("current snapshot: %w", errors.New(stuck)),
			),
			headErr: stuckErr,
			want: []api.RenderFailure{
				plexFailed,
				{Parent: api.RenderIncomplete, Message: "base side: entry: boom (flate could not finish this side's render; the diff can miss changes or show changes that are not real)"},
				headStuck,
			},
		},
		{
			name:      "a resource failure alone",
			adviseErr: errors.Join(resourceErr),
			want:      []api.RenderFailure{plexFailed},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := side{failed: statuses(orchestrator.OutcomeFailed, plex), err: resourceErr}
			head := side{err: tc.headErr}
			if got := diffFailures(tc.adviseErr, tc.remaining, base, head); !slices.Equal(got, tc.want) {
				t.Errorf("diffFailures = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestWithheldParents builds the sides in the shapes flate v0.8.1 reports them
// (which parents it lists in Failed and Unavailable, which batches it emits)
// and checks which parents are withheld, under which cause, from which side.
func TestWithheldParents(t *testing.T) {
	t.Parallel()
	apps, extra, demo, git := ksID("flux-system", "apps"), ksID("flux-system", "extra"), hrID("default", "demo"),
		manifest.NamedResource{Group: manifest.SourceDomain, Kind: manifest.KindGitRepository, Namespace: "flux-system", Name: "flux-system"}
	type want struct {
		cause manifest.NamedResource
		side  api.FailureSide
	}
	cases := []struct {
		name       string
		base, head side
		want       map[manifest.NamedResource]want
	}{
		{
			// Head breaks KS apps; extra is blocked on it; HR demo is only
			// unavailable (a direct product), so it folds into apps.
			name: "a failed KS, its blocked dependent and its unavailable child",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{demo: 2, apps: 1, extra: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{demo: apps},
			},
			head: side{
				failed:      union(statuses(orchestrator.OutcomeFailed, apps), statuses(orchestrator.OutcomeBlocked, extra)),
				unavailable: union(statuses(orchestrator.OutcomeFailed, apps, demo), statuses(orchestrator.OutcomeBlocked, extra)),
			},
			want: map[manifest.NamedResource]want{
				apps: {apps, api.SideHead}, extra: {extra, api.SideHead}, demo: {apps, api.SideHead},
			},
		},
		{
			name: "a KS suspended on head",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 3, apps: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{git: entryID, apps: entryID, extra: entryID, demo: apps},
			},
			head: side{
				manifests:   batches(map[manifest.NamedResource]int{entryID: 3}),
				producer:    map[manifest.NamedResource]manifest.NamedResource{git: entryID, apps: entryID, extra: entryID},
				unavailable: statuses(orchestrator.OutcomeSuspended, apps),
			},
			want: map[manifest.NamedResource]want{apps: {apps, api.SideHead}},
		},
		{
			// KS apps is deleted on head; its producer (the entry) rendered there,
			// so apps and demo are genuine removals. Only the blocked extra is
			// withheld.
			name: "a deleted dependency",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{demo: 2, entryID: 3, apps: 1, extra: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{git: entryID, apps: entryID, extra: entryID, demo: apps},
			},
			head: side{
				manifests:   batches(map[manifest.NamedResource]int{entryID: 2}),
				producer:    map[manifest.NamedResource]manifest.NamedResource{git: entryID, extra: entryID},
				failed:      statuses(orchestrator.OutcomeBlocked, extra),
				unavailable: statuses(orchestrator.OutcomeBlocked, extra),
			},
			want: map[manifest.NamedResource]want{extra: {extra, api.SideHead}},
		},
		{
			// Head breaks the entry chain: flate's Unavailable lists only the top
			// two; the walk carries it down the whole subtree.
			name: "a four-level chain with only the top unavailable",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{
					ksID("flux-system", "flux-instance"): 1, hrID("flux-system", "flux-instance"): 1,
					ksID("flux-system", "flux-system"): 1, ksID("media", "sonarr"): 1, hrID("media", "sonarr"): 4,
				}),
				producer: map[manifest.NamedResource]manifest.NamedResource{
					hrID("flux-system", "flux-instance"): ksID("flux-system", "flux-instance"),
					ksID("flux-system", "flux-system"):   hrID("flux-system", "flux-instance"),
					ksID("media", "sonarr"):              ksID("flux-system", "flux-system"),
					hrID("media", "sonarr"):              ksID("media", "sonarr"),
				},
			},
			head: side{
				failed:      statuses(orchestrator.OutcomeFailed, ksID("flux-system", "flux-instance")),
				unavailable: statuses(orchestrator.OutcomeFailed, ksID("flux-system", "flux-instance"), hrID("flux-system", "flux-instance")),
			},
			want: map[manifest.NamedResource]want{
				ksID("flux-system", "flux-instance"): {ksID("flux-system", "flux-instance"), api.SideHead},
				hrID("flux-system", "flux-instance"): {ksID("flux-system", "flux-instance"), api.SideHead},
				ksID("flux-system", "flux-system"):   {ksID("flux-system", "flux-instance"), api.SideHead},
				ksID("media", "sonarr"):              {ksID("flux-system", "flux-instance"), api.SideHead},
				hrID("media", "sonarr"):              {ksID("flux-system", "flux-instance"), api.SideHead},
			},
		},
		{
			// The blocked runners KS had no batch on base either: withheld, with
			// nothing to count.
			name: "a failed KS and a blocked KS with no output",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{ksID("arc", "arc"): 1, hrID("arc", "arc"): 10}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{hrID("arc", "arc"): ksID("arc", "arc")},
			},
			head: side{
				failed: union(statuses(orchestrator.OutcomeFailed, ksID("arc", "arc")),
					statuses(orchestrator.OutcomeBlocked, ksID("arc", "runners"))),
				unavailable: union(statuses(orchestrator.OutcomeFailed, ksID("arc", "arc"), hrID("arc", "arc")),
					statuses(orchestrator.OutcomeBlocked, ksID("arc", "runners"))),
			},
			want: map[manifest.NamedResource]want{
				ksID("arc", "arc"):     {ksID("arc", "arc"), api.SideHead},
				hrID("arc", "arc"):     {ksID("arc", "arc"), api.SideHead},
				ksID("arc", "runners"): {ksID("arc", "runners"), api.SideHead},
			},
		},
		{
			name: "a suspended KS and its HelmRelease",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{ksID("media", "sonarr"): 8, hrID("media", "sonarr"): 4}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{hrID("media", "sonarr"): ksID("media", "sonarr")},
			},
			head: side{unavailable: statuses(orchestrator.OutcomeSuspended, ksID("media", "sonarr"), hrID("media", "sonarr"))},
			want: map[manifest.NamedResource]want{
				ksID("media", "sonarr"): {ksID("media", "sonarr"), api.SideHead},
				hrID("media", "sonarr"): {ksID("media", "sonarr"), api.SideHead},
			},
		},
		{
			name: "present on both sides under an unavailable ancestor is not withheld",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{apps: 1, demo: 2}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{demo: apps},
			},
			head: side{
				manifests:   batches(map[manifest.NamedResource]int{demo: 2}),
				producer:    map[manifest.NamedResource]manifest.NamedResource{demo: apps},
				unavailable: statuses(orchestrator.OutcomeSuspended, apps),
			},
			want: map[manifest.NamedResource]want{apps: {apps, api.SideHead}},
		},
		{
			name: "missing on a side whose chain rendered there is a genuine removal",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 2, apps: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{apps: entryID, extra: entryID},
			},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{extra: entryID},
			},
			want: map[manifest.NamedResource]want{},
		},
		{
			name: "a producer cycle terminates",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{apps: 1, extra: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{apps: extra, extra: apps},
			},
			head: side{unavailable: statuses(orchestrator.OutcomeSuspended, extra)},
			want: map[manifest.NamedResource]want{apps: {extra, api.SideHead}, extra: {extra, api.SideHead}},
		},
		{
			// A flux-operator bootstrap chain: KS flux-instance emits HR
			// flux-instance, which emits KS flux-system, which emits KS
			// flux-instance. Both unavailable members are their own cause; what
			// hangs off the cycle, unavailable or not, folds into the last
			// unavailable member its climb meets.
			name: "unavailable members of a producer cycle",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{
					ksID("flux-system", "flux-instance"): 1, hrID("flux-system", "flux-instance"): 1,
					ksID("flux-system", "flux-system"): 1, ksID("media", "sonarr"): 1,
				}),
				producer: map[manifest.NamedResource]manifest.NamedResource{
					hrID("flux-system", "flux-instance"): ksID("flux-system", "flux-instance"),
					ksID("flux-system", "flux-system"):   hrID("flux-system", "flux-instance"),
					ksID("flux-system", "flux-instance"): ksID("flux-system", "flux-system"),
					ksID("media", "sonarr"):              ksID("flux-system", "flux-system"),
				},
			},
			head: side{unavailable: statuses(orchestrator.OutcomeSuspended,
				ksID("flux-system", "flux-instance"), hrID("flux-system", "flux-instance"), ksID("media", "sonarr"))},
			want: map[manifest.NamedResource]want{
				ksID("flux-system", "flux-instance"): {ksID("flux-system", "flux-instance"), api.SideHead},
				hrID("flux-system", "flux-instance"): {hrID("flux-system", "flux-instance"), api.SideHead},
				ksID("flux-system", "flux-system"):   {ksID("flux-system", "flux-instance"), api.SideHead},
				ksID("media", "sonarr"):              {ksID("flux-system", "flux-instance"), api.SideHead},
			},
		},
		{
			// flate can key a failed producer's Unavailable entry by its binding
			// slot rather than its own identity: raw Failed alone still withholds
			// it and what it emitted.
			name: "raw Failed is the only evidence",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{apps: 1, demo: 2}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{demo: apps},
			},
			head: side{failed: statuses(orchestrator.OutcomeFailed, apps)},
			want: map[manifest.NamedResource]want{apps: {apps, api.SideHead}, demo: {apps, api.SideHead}},
		},
		{
			name: "only the side that could not render has the producer edge",
			base: side{manifests: batches(map[manifest.NamedResource]int{demo: 2})},
			head: side{
				producer:    map[manifest.NamedResource]manifest.NamedResource{demo: apps},
				unavailable: statuses(orchestrator.OutcomeSuspended, apps),
			},
			want: map[manifest.NamedResource]want{apps: {apps, api.SideHead}, demo: {apps, api.SideHead}},
		},
		{
			name: "unavailable on both sides",
			base: side{unavailable: statuses(orchestrator.OutcomeFailed, apps)},
			head: side{unavailable: statuses(orchestrator.OutcomeFailed, apps)},
			want: map[manifest.NamedResource]want{apps: {apps, api.SideBoth}},
		},
		{
			// A fix PR: the base side could not render, the head restored it.
			name: "unavailable on base withholds the head's output",
			base: side{failed: statuses(orchestrator.OutcomeFailed, apps), unavailable: statuses(orchestrator.OutcomeFailed, apps, demo)},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{apps: 1, demo: 2}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{demo: apps},
			},
			want: map[manifest.NamedResource]want{apps: {apps, api.SideBase}, demo: {apps, api.SideBase}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := withheldParents(tc.base, tc.head)
			if len(got) != len(tc.want) {
				t.Errorf("withheld %d parents %v, want %d", len(got), slices.Collect(maps.Keys(got)), len(tc.want))
			}
			for p, w := range tc.want {
				g, ok := got[p]
				if !ok || g.cause != w.cause || g.side != w.side {
					t.Errorf("withheld[%v] = %+v (present %v), want cause %v on %q", p, g, ok, w.cause, w.side)
				}
			}
		})
	}
}

// TestUnfinishedRenderWithholdsNothing: on a side flate could not finish, a
// parent missing there looks the same whether it never ran or the PR adds or
// removes it (flate reports the stuck Kustomization Ready/Passed, like a
// finished one). So nothing is withheld for that side: every batch reaches
// pairing, a removal stays a removal, and the side's RenderIncomplete failure
// fails the check.
func TestUnfinishedRenderWithholdsNothing(t *testing.T) {
	t.Parallel()
	const stuck = "schedule: Kustomization.kustomize.toolkit.fluxcd.io/media/immich exceeded 32 redispatches; reconcile did not converge"
	const hint = " (flate could not finish this side's render; the diff can miss changes or show changes that are not real)"
	immich, newKS, newHR, goneKS, goneHR := ksID("media", "immich"), ksID("media", "new"), hrID("media", "new"), ksID("media", "gone"), hrID("media", "gone")
	queued, immichHR := ksID("media", "queued"), hrID("media", "immich")
	passed := map[manifest.NamedResource]orchestrator.StatusInfo{
		immich: {Status: orchestrator.StatusReady, Reason: "Succeeded", Outcome: orchestrator.OutcomePassed},
	}
	// A Kustomization the unfinished side left Pending is not withheld either.
	pending := map[manifest.NamedResource]orchestrator.StatusInfo{
		immich: passed[immich],
		queued: {Status: orchestrator.StatusPending, Outcome: orchestrator.OutcomePending},
	}
	baseErr := fmt.Errorf("cluster . orig snapshot: %w", errors.New(stuck))
	headErr := fmt.Errorf("cluster . current snapshot: %w", errors.New(stuck))

	cases := []struct {
		name                 string
		adviseErr, remaining error
		base, head           side
		wantFailure          string
		wantRemoved          []manifest.NamedResource
	}{
		{
			// The PR adds KS and HR new. The base never finished immich, which
			// the head rendered.
			name:      "a new app on an unfinished base",
			adviseErr: baseErr, remaining: fmt.Errorf("orig snapshot: %w", errors.New(stuck)),
			base: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{immich: entryID},
				statuses:  pending,
				err:       baseErr,
			},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 2, immich: 6, newKS: 1, newHR: 3, queued: 2}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{immich: entryID, newKS: entryID, newHR: newKS, queued: entryID},
			},
			wantFailure: "base side: " + stuck + hint,
		},
		{
			// The PR removes KS gone and its HR. The head never finished immich,
			// which the base rendered.
			name:      "an app removed on an unfinished head",
			adviseErr: headErr, remaining: fmt.Errorf("current snapshot: %w", errors.New(stuck)),
			base: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 2, immich: 6, goneKS: 1, goneHR: 3, immichHR: 4}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{immich: entryID, goneKS: entryID, goneHR: goneKS, immichHR: immich},
			},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{immich: entryID},
				statuses:  passed,
				err:       headErr,
			},
			wantFailure: "head side: " + stuck + hint,
			wantRemoved: []manifest.NamedResource{goneKS, goneHR},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := []api.RenderFailure{{Parent: api.RenderIncomplete, Message: tc.wantFailure}}
			if got := diffFailures(tc.adviseErr, tc.remaining, tc.base, tc.head); !slices.Equal(got, want) {
				t.Errorf("diffFailures = %+v, want %+v", got, want)
			}
			// As diffTrees does: on the unfinished side a Passed status without a
			// batch (immich, still queued) does not prove its HelmRelease removed.
			base, head := tc.base, tc.head
			markUnfinished(incompleteRenders(tc.adviseErr, tc.remaining, base, head), &base, &head)
			if !base.unfinished && !head.unfinished {
				t.Error("no side marked unfinished")
			}
			withheld := withheldParents(tc.base, tc.head)
			if len(withheld) != 0 {
				t.Errorf("withheld %v, want nothing", slices.Collect(maps.Keys(withheld)))
			}
			unchanged := unchangedParents(tc.base, tc.head)
			for _, s := range []side{tc.base, tc.head} {
				if kept := dropParents(s.manifests, withheld, unchanged); len(kept) != len(s.manifests) {
					t.Errorf("pairing keeps %v of %v", slices.Collect(maps.Keys(kept)), slices.Collect(maps.Keys(s.manifests)))
				}
			}
			wantRemoved := map[manifest.NamedResource]struct{}{}
			for _, p := range tc.wantRemoved {
				wantRemoved[p] = struct{}{}
			}
			if got := removedParents(base, head, withheld); !maps.Equal(got, wantRemoved) {
				t.Errorf("removedParents = %v, want %v", slices.Collect(maps.Keys(got)), tc.wantRemoved)
			}
		})
	}
}

func TestDropParents(t *testing.T) {
	t.Parallel()
	apps, extra, demo := ksID("flux-system", "apps"), ksID("flux-system", "extra"), hrID("default", "demo")
	in := batches(map[manifest.NamedResource]int{apps: 1, extra: 1, demo: 2})
	got := dropParents(in, map[manifest.NamedResource]withheldParent{apps: {cause: apps}}, map[manifest.NamedResource]struct{}{extra: {}})
	if len(got) != 1 || len(got[demo]) != 2 {
		t.Errorf("dropParents = %v, want only %v's 2 docs", got, demo)
	}
	if len(in) != 3 {
		t.Errorf("dropParents mutated its input: %v", in)
	}
}

// TestUnchangedParents: a batch on one side only whose parent the other side
// reports Unchanged is an unchanged prerequisite, whichever side rendered it.
func TestUnchangedParents(t *testing.T) {
	t.Parallel()
	apps, extra := ksID("flux-system", "apps"), ksID("flux-system", "extra")
	set := func(ids ...manifest.NamedResource) map[manifest.NamedResource]struct{} {
		out := map[manifest.NamedResource]struct{}{}
		for _, id := range ids {
			out[id] = struct{}{}
		}
		return out
	}
	cases := []struct {
		name       string
		base, head side
		want       map[manifest.NamedResource]struct{}
	}{
		{
			// extra no longer dependsOn apps: base rendered apps only to evaluate it.
			name: "base-only prerequisite",
			base: side{manifests: batches(map[manifest.NamedResource]int{apps: 2, extra: 1})},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{extra: 1}),
				statuses:  union(statuses(orchestrator.OutcomeUnchanged, apps), statuses(orchestrator.OutcomePassed, extra)),
			},
			want: set(apps),
		},
		{
			name: "head-only prerequisite",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{extra: 1}),
				statuses:  statuses(orchestrator.OutcomeUnchanged, apps),
			},
			head: side{manifests: batches(map[manifest.NamedResource]int{apps: 2, extra: 1})},
			want: set(apps),
		},
		{
			name: "passed on the other side is a genuine change",
			base: side{manifests: batches(map[manifest.NamedResource]int{apps: 2})},
			head: side{statuses: statuses(orchestrator.OutcomePassed, apps)},
			want: set(),
		},
		{
			name: "no status on the other side is not proof",
			base: side{manifests: batches(map[manifest.NamedResource]int{apps: 2})},
			head: side{},
			want: set(),
		},
		{
			name: "output on both sides pairs normally",
			base: side{manifests: batches(map[manifest.NamedResource]int{apps: 2}), statuses: statuses(orchestrator.OutcomeUnchanged, apps)},
			head: side{manifests: batches(map[manifest.NamedResource]int{apps: 2}), statuses: statuses(orchestrator.OutcomeUnchanged, apps)},
			want: set(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := unchangedParents(tc.base, tc.head); !maps.Equal(got, tc.want) {
				t.Errorf("unchangedParents = %v, want %v", slices.Collect(maps.Keys(got)), slices.Collect(maps.Keys(tc.want)))
			}
		})
	}
}

// TestWithholdingDisclosure runs withheldParents into withheldWarnings and
// withheldCount on a flux-operator bootstrap cycle (KS flux-instance emits HR
// flux-instance, which emits KS flux-system, which emits KS flux-instance).
// flate gives the products of an unavailable member that member's own status,
// so a product repeating its producer's status is explained by it (by its
// RenderFailure or its caution) and counted under it, while a cycle whose
// members all repeat one status still gets exactly one caution.
func TestWithholdingDisclosure(t *testing.T) {
	t.Parallel()
	fiKS, fiHR, fsKS := ksID("flux-system", "flux-instance"), hrID("flux-system", "flux-instance"), ksID("flux-system", "flux-system")
	cycle := side{
		manifests: batches(map[manifest.NamedResource]int{fiKS: 1, fiHR: 1, fsKS: 3}),
		producer:  map[manifest.NamedResource]manifest.NamedResource{fiHR: fiKS, fsKS: fiHR, fiKS: fsKS},
	}
	cases := []struct {
		name         string
		head         side // base is the cycle, rendered
		failures     []api.RenderFailure
		wantWarnings []string // "Resource: Detail"
		wantCount    int
	}{
		{
			name:     "a failed root a RenderFailure lists explains its product",
			head:     side{failed: statuses(orchestrator.OutcomeFailed, fiKS), unavailable: statuses(orchestrator.OutcomeFailed, fiKS, fiHR)},
			failures: []api.RenderFailure{{Parent: parentLabel(fiKS), Message: "msg Failed", Side: api.SideHead}},
			// The HR and the KS flux-system it emitted; the listed KS is not counted.
			wantCount: 2,
		},
		{
			name: "a cycle whose members all repeat a listed failure",
			head: side{
				failed:      statuses(orchestrator.OutcomeFailed, fiKS),
				unavailable: statuses(orchestrator.OutcomeFailed, fiKS, fiHR, fsKS),
			},
			failures:  []api.RenderFailure{{Parent: parentLabel(fiKS), Message: "msg Failed", Side: api.SideHead}},
			wantCount: 2,
		},
		{
			name: "a suspended root explains its product",
			head: side{unavailable: statuses(orchestrator.OutcomeSuspended, fiKS, fiHR)},
			wantWarnings: []string{
				"Kustomization flux-system/flux-instance: suspended on head (msg Suspended); its 1 rendered resource and 2 apps under it are left out of the diff",
			},
			wantCount: 3,
		},
		{
			// Every member is its own cause and repeats the next one's status:
			// the member that sorts first stands for the cycle.
			name: "a cycle whose members all repeat one suspension",
			head: side{unavailable: statuses(orchestrator.OutcomeSuspended, fiKS, fiHR, fsKS)},
			wantWarnings: []string{
				"HelmRelease flux-system/flux-instance: suspended on head (msg Suspended); its 1 rendered resource and 2 apps under it are left out of the diff",
			},
			wantCount: 3,
		},
		{
			name: "a product with a status of its own is disclosed too",
			head: side{unavailable: union(statuses(orchestrator.OutcomeSuspended, fiKS), statuses(orchestrator.OutcomeSkipped, fiHR))},
			wantWarnings: []string{
				"HelmRelease flux-system/flux-instance: skipped on head (msg Skipped); its 1 rendered resource is left out of the diff",
				"Kustomization flux-system/flux-instance: suspended on head (msg Suspended); its 1 rendered resource and 1 app under it are left out of the diff",
			},
			wantCount: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			withheld := withheldParents(cycle, tc.head)
			var warnings []string
			for _, w := range withheldWarnings(withheld, nil, cycle, tc.head, tc.failures) {
				warnings = append(warnings, w.Resource+": "+w.Detail)
			}
			if !slices.Equal(warnings, tc.wantWarnings) {
				t.Errorf("warnings = %q, want %q", warnings, tc.wantWarnings)
			}
			if got := withheldCount(withheld, nil, cycle, tc.head, tc.failures); got != tc.wantCount {
				t.Errorf("withheldCount = %d, want %d", got, tc.wantCount)
			}
		})
	}
}

func TestWithheldCount(t *testing.T) {
	t.Parallel()
	apps, demo, runners, prereq := ksID("flux-system", "apps"), hrID("default", "demo"), ksID("arc", "runners"), ksID("flux-system", "prereq")
	base := side{manifests: batches(map[manifest.NamedResource]int{apps: 1, prereq: 2})}
	head := side{manifests: batches(map[manifest.NamedResource]int{demo: 2})}
	withheld := map[manifest.NamedResource]withheldParent{
		apps:    {cause: apps},    // listed in failures
		demo:    {cause: apps},    // counted
		runners: {cause: runners}, // no output on either side
		prereq:  {cause: apps},    // unchanged: the head reports it Unchanged
	}
	unchanged := map[manifest.NamedResource]struct{}{prereq: {}}
	failures := []api.RenderFailure{{Parent: parentLabel(apps), Side: api.SideHead}}
	if got := withheldCount(withheld, unchanged, base, head, failures); got != 1 {
		t.Errorf("withheldCount = %d, want 1 (only %v)", got, demo)
	}
}

func TestRenderedParents(t *testing.T) {
	t.Parallel()
	apps, extra, demo := ksID("flux-system", "apps"), ksID("flux-system", "extra"), hrID("default", "demo")
	source := manifest.NamedResource{Group: manifest.SourceDomain, Kind: manifest.KindOCIRepository, Namespace: "flux-system", Name: "charts"}
	cases := []struct {
		name       string
		base, head side
		want       int
	}{
		{"nothing rendered", side{}, side{}, 0},
		{
			name: "the side that ran more",
			base: side{manifests: batches(map[manifest.NamedResource]int{entryID: 1, apps: 2})},
			head: side{manifests: batches(map[manifest.NamedResource]int{entryID: 1, apps: 2, demo: 3})},
			want: 3,
		},
		{
			// A failed parent cost its render; the one blocked behind it never ran.
			name: "failed counts, blocked does not",
			head: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1}),
				failed:    union(statuses(orchestrator.OutcomeFailed, apps), statuses(orchestrator.OutcomeBlocked, extra)),
			},
			want: 2,
		},
		{"a failed source is not a parent", side{}, side{failed: statuses(orchestrator.OutcomeFailed, source)}, 0},
		{"documents with no producing parent", side{manifests: batches(map[manifest.NamedResource]int{{}: 2})}, side{}, 0},
		{
			name: "a parent with output that also failed counts once",
			base: side{manifests: batches(map[manifest.NamedResource]int{apps: 1}), failed: statuses(orchestrator.OutcomeFailed, apps)},
			want: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := renderedParents(tc.base, tc.head); got != tc.want {
				t.Errorf("renderedParents = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWithheldWarnings(t *testing.T) {
	t.Parallel()
	sonarr, sonarrHR, prereq := ksID("media", "sonarr"), hrID("media", "sonarr"), ksID("media", "prereq")
	git := manifest.NamedResource{Group: manifest.SourceDomain, Kind: manifest.KindGitRepository, Namespace: "flux-system", Name: "apps"}
	suspended := orchestrator.StatusInfo{Outcome: orchestrator.OutcomeSuspended, Message: "suspended"}
	skipped := orchestrator.StatusInfo{Outcome: orchestrator.OutcomeSkipped, Message: "secret media/creds not found"}

	cases := []struct {
		name       string
		withheld   map[manifest.NamedResource]withheldParent
		unchanged  map[manifest.NamedResource]struct{}
		base, head side
		failures   []api.RenderFailure
		want       []api.Warning
	}{
		{
			name: "suspended root with its resource and app counts",
			withheld: map[manifest.NamedResource]withheldParent{
				sonarr:   {cause: sonarr, info: suspended, side: api.SideHead},
				sonarrHR: {cause: sonarr, info: suspended, side: api.SideHead},
			},
			base: side{manifests: batches(map[manifest.NamedResource]int{sonarr: 8, sonarrHR: 4})},
			want: []api.Warning{{
				Level: api.LevelCaution, Rule: "diff-withheld", Resource: "Kustomization media/sonarr",
				Detail: "suspended on head; its 8 rendered resources and 1 app under it are left out of the diff",
			}},
		},
		{
			// prereq rendered on base only as an unchanged prerequisite: it hides
			// nothing, so it is not an app under sonarr.
			name: "an unchanged parent is not counted under its root",
			withheld: map[manifest.NamedResource]withheldParent{
				sonarr:   {cause: sonarr, info: suspended, side: api.SideHead},
				sonarrHR: {cause: sonarr, info: suspended, side: api.SideHead},
				prereq:   {cause: sonarr, info: suspended, side: api.SideHead},
			},
			unchanged: map[manifest.NamedResource]struct{}{prereq: {}},
			base:      side{manifests: batches(map[manifest.NamedResource]int{sonarr: 8, sonarrHR: 4, prereq: 2})},
			want: []api.Warning{{
				Level: api.LevelCaution, Rule: "diff-withheld", Resource: "Kustomization media/sonarr",
				Detail: "suspended on head; its 8 rendered resources and 1 app under it are left out of the diff",
			}},
		},
		{
			name: "skipped root with only apps under it",
			withheld: map[manifest.NamedResource]withheldParent{
				sonarr:   {cause: sonarr, info: skipped, side: api.SideBase},
				sonarrHR: {cause: sonarr, info: skipped, side: api.SideBase},
			},
			head: side{manifests: batches(map[manifest.NamedResource]int{sonarrHR: 4})},
			want: []api.Warning{{
				Level: api.LevelCaution, Rule: "diff-withheld", Resource: "Kustomization media/sonarr",
				Detail: "skipped on base (secret media/creds not found); the 1 app under it is left out of the diff",
			}},
		},
		{
			name: "a root a RenderFailure explains",
			withheld: map[manifest.NamedResource]withheldParent{
				sonarr:   {cause: sonarr, info: orchestrator.StatusInfo{Outcome: orchestrator.OutcomeFailed}, side: api.SideHead},
				sonarrHR: {cause: sonarr, side: api.SideHead},
			},
			base:     side{manifests: batches(map[manifest.NamedResource]int{sonarr: 8, sonarrHR: 4})},
			failures: []api.RenderFailure{{Parent: "Kustomization media/sonarr", Side: api.SideHead}},
			want:     nil,
		},
		{
			name:     "a source root with no output",
			withheld: map[manifest.NamedResource]withheldParent{git: {cause: git, info: skipped, side: api.SideHead}},
			want:     nil,
		},
		{
			// flate discloses a suspension even when nothing is withheld.
			name:     "a Kustomization suspended on both sides with no output",
			withheld: map[manifest.NamedResource]withheldParent{sonarr: {cause: sonarr, info: suspended, side: api.SideBoth}},
			want: []api.Warning{{
				Level: api.LevelCaution, Rule: "diff-withheld", Resource: "Kustomization media/sonarr",
				Detail: "suspended on base and head; its changes are left out of the diff",
			}},
		},
		{
			// flate copies a status only within one side, so the HelmRelease
			// suspended on head repeats nothing of its producer's base suspension.
			name: "a suspension moved from a Kustomization on base to its HelmRelease on head",
			withheld: map[manifest.NamedResource]withheldParent{
				sonarr:   {cause: sonarr, info: suspended, side: api.SideBase},
				sonarrHR: {cause: sonarrHR, info: suspended, side: api.SideHead},
			},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{sonarr: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{sonarrHR: sonarr},
			},
			want: []api.Warning{
				{
					Level: api.LevelCaution, Rule: "diff-withheld", Resource: "HelmRelease media/sonarr",
					Detail: "suspended on head; its changes are left out of the diff",
				},
				{
					Level: api.LevelCaution, Rule: "diff-withheld", Resource: "Kustomization media/sonarr",
					Detail: "suspended on base; its 1 rendered resource is left out of the diff",
				},
			},
		},
		{
			name: "a product failing with a message of its own under a listed root",
			withheld: map[manifest.NamedResource]withheldParent{
				sonarr:   {cause: sonarr, info: orchestrator.StatusInfo{Outcome: orchestrator.OutcomeFailed, Message: "kustomize build failed"}, side: api.SideHead},
				sonarrHR: {cause: sonarrHR, info: orchestrator.StatusInfo{Outcome: orchestrator.OutcomeFailed, Message: "chart not found"}, side: api.SideHead},
			},
			base: side{
				manifests: batches(map[manifest.NamedResource]int{sonarr: 1, sonarrHR: 2}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{sonarrHR: sonarr},
			},
			failures: []api.RenderFailure{{Parent: "Kustomization media/sonarr", Side: api.SideHead}},
			want: []api.Warning{{
				Level: api.LevelCaution, Rule: "diff-withheld", Resource: "HelmRelease media/sonarr",
				Detail: "failed on head (chart not found); its 2 rendered resources are left out of the diff",
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := withheldWarnings(tc.withheld, tc.unchanged, tc.base, tc.head, tc.failures); !slices.Equal(got, tc.want) {
				t.Errorf("withheldWarnings = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRemovedParents(t *testing.T) {
	t.Parallel()
	apps, extra, dep, demo := ksID("flux-system", "apps"), ksID("flux-system", "extra"), ksID("flux-system", "dep"), hrID("default", "demo")
	// base: the entry batch emits apps, extra and dep; apps' batch emits demo.
	base := side{
		manifests: batches(map[manifest.NamedResource]int{entryID: 3, apps: 1, demo: 2}),
		producer:  map[manifest.NamedResource]manifest.NamedResource{apps: entryID, extra: entryID, dep: entryID, demo: apps},
	}
	// headWith is a head whose entry batch emits only extra, plus extra evidence.
	headWith := func(evidence func(h *side)) side {
		h := side{
			manifests: batches(map[manifest.NamedResource]int{entryID: 1}),
			producer:  map[manifest.NamedResource]manifest.NamedResource{extra: entryID},
		}
		if evidence != nil {
			evidence(&h)
		}
		return h
	}
	set := func(ids ...manifest.NamedResource) map[manifest.NamedResource]struct{} {
		out := map[manifest.NamedResource]struct{}{}
		for _, id := range ids {
			out[id] = struct{}{}
		}
		return out
	}

	cases := []struct {
		name       string
		base, head side
		withheld   map[manifest.NamedResource]withheldParent
		want       map[manifest.NamedResource]struct{}
	}{
		{
			// The entry rendered on head without apps: apps, and demo under it,
			// are gone; so is dep, which head has no evidence of either.
			name: "a removed KS and everything under it",
			base: base, head: headWith(nil),
			want: set(apps, demo, dep),
		},
		{
			name: "a dependency in head Objects (catalog-only) is present",
			base: base, head: headWith(func(h *side) { h.objects = []manifest.BaseManifest{ksObject(t, dep)} }),
			want: set(apps, demo),
		},
		{
			name: "a dependency failed on head is unknown",
			base: base, head: headWith(func(h *side) { h.failed = statuses(orchestrator.OutcomeFailed, dep) }),
			want: set(apps, demo),
		},
		{
			name: "a dependency unavailable on head is unknown",
			base: base, head: headWith(func(h *side) { h.unavailable = statuses(orchestrator.OutcomeSuspended, dep) }),
			want: set(apps, demo),
		},
		{
			name: "a dependency withheld for something on head is unknown",
			base: base, head: headWith(nil),
			withheld: map[manifest.NamedResource]withheldParent{dep: {cause: dep, side: api.SideHead}},
			want:     set(apps, demo),
		},
		{
			// demo failed on base only; apps rendered on head without emitting it.
			name: "an object failing on base only that the PR removes",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1, apps: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{apps: entryID, demo: apps},
			},
			head: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1, apps: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{apps: entryID},
			},
			withheld: map[manifest.NamedResource]withheldParent{demo: {cause: demo, side: api.SideBase}},
			want:     set(demo),
		},
		{
			// The entry did not render on head (changed-only), and apps is an
			// unchanged catalog-only Object there: nothing is proven gone.
			name: "a dependency whose producer has no head batch",
			base: base,
			head: side{objects: []manifest.BaseManifest{ksObject(t, apps), ksObject(t, extra), ksObject(t, dep)}},
			want: set(),
		},
		{
			// apps rendered on head to nothing: flate omits its empty batch, but
			// its Passed status shows it rendered without emitting demo.
			name: "a producer that rendered to nothing on head",
			base: base,
			head: headWith(func(h *side) {
				h.producer[apps] = entryID
				h.statuses = map[manifest.NamedResource]orchestrator.StatusInfo{apps: {Status: orchestrator.StatusReady, Outcome: orchestrator.OutcomePassed}}
			}),
			want: set(demo, dep),
		},
		{
			// On a head flate could not finish, a Kustomization still queued
			// reports Passed too: without a batch nothing under it is proven gone.
			name: "a Passed producer without a batch on an unfinished head",
			base: base,
			head: headWith(func(h *side) {
				h.producer[apps] = entryID
				h.statuses = map[manifest.NamedResource]orchestrator.StatusInfo{apps: {Status: orchestrator.StatusReady, Outcome: orchestrator.OutcomePassed}}
				h.unfinished = true
			}),
			want: set(dep),
		},
		{
			// apps is gone, so demo, which apps emitted on base, is gone too.
			name: "a dependency whose producer was itself removed",
			base: side{
				manifests: batches(map[manifest.NamedResource]int{entryID: 1, apps: 1}),
				producer:  map[manifest.NamedResource]manifest.NamedResource{apps: entryID, demo: apps},
			},
			head: side{manifests: batches(map[manifest.NamedResource]int{entryID: 1})},
			want: set(apps, demo),
		},
		{
			name: "an entry-declared KS (no producer) missing from head Objects",
			base: side{manifests: batches(map[manifest.NamedResource]int{apps: 1})},
			head: side{objects: []manifest.BaseManifest{ksObject(t, extra)}},
			want: set(apps),
		},
		{
			// HelmRelease presence is not provable from head Objects.
			name: "a HelmRelease with no producer",
			base: side{manifests: batches(map[manifest.NamedResource]int{demo: 2})},
			head: side{},
			want: set(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := removedParents(tc.base, tc.head, tc.withheld); !maps.Equal(got, tc.want) {
				t.Errorf("removedParents = %v, want %v", slices.Collect(maps.Keys(got)), slices.Collect(maps.Keys(tc.want)))
			}
		})
	}
}

func TestFluxObjects(t *testing.T) {
	t.Parallel()
	git, err := manifest.ParseDoc(map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "flux-system", "namespace": "flux-system"},
		"spec":     map[string]any{"url": "https://example.test/cluster.git", "interval": "1h"},
	}, manifest.ParseDocOptions{})
	if err != nil {
		t.Fatalf("ParseDoc: %v", err)
	}
	apps := ksObject(t, ksID("flux-system", "apps"))
	if got := fluxObjects([]manifest.BaseManifest{git.Object, apps}); len(got) != 1 || got[0] != apps {
		t.Errorf("fluxObjects = %v, want only the Kustomization", got)
	}
}

func TestAppendEngineWarnings(t *testing.T) {
	t.Parallel()
	caution := api.Warning{Level: api.LevelCaution, Rule: "dangling-dependson", Resource: "Kustomization flux-system/apps"}
	cases := []struct {
		name        string
		groups      [][]api.Warning
		wantRoutine bool
		wantCount   int
	}{
		{"no engine cautions keep a routine diff routine", [][]api.Warning{nil, {}}, true, 0},
		{"any appended caution clears routine", [][]api.Warning{nil, {caution}}, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := api.DiffResult{Routine: true}
			appendEngineWarnings(&result, tc.groups...)
			if result.Routine != tc.wantRoutine || len(result.Warnings) != tc.wantCount {
				t.Errorf("result = routine %v with %d warnings, want routine %v with %d", result.Routine, len(result.Warnings), tc.wantRoutine, tc.wantCount)
			}
		})
	}
}
