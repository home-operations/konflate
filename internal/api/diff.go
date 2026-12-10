// Package api defines the JSON types shared between the konflate server and
// the browser frontend. These types are the contract — change them carefully,
// as the TypeScript diff-viewer component is generated from them.
//
// Design principles:
//   - Every field carries only data the frontend consumes. Go-internal types
//     (template.HTML, template.CSS) are replaced with plain strings.
//   - Syntax-highlighted token spans are pre-rendered on the server as HTML
//     strings. The frontend inserts them via textContent of a container that
//     holds pre-escaped markup — never innerHTML of raw server data. The only
//     safe use is setting .innerHTML on a <td> whose content was produced by
//     chroma's HTML formatter (which HTML-escapes all token text).
//   - The tree hierarchy mirrors flate's treeParent → treeKind → treeItem
//     exactly so the frontend tree component has no remapping to do.
//   - Both unified and side-by-side rows are included in every DiffResource.
//     The frontend toggles visibility with CSS, not by re-fetching.
//   - Row/cell kinds ("ctx","add","del","blank") and resource statuses
//     ("changed","added","removed") are string constants so the TypeScript
//     types can use string literal unions without a code-generation step.
package api

import "strings"

// DiffResult is the top-level payload for GET /api/prs/{number}/diff.
// It is the JSON equivalent of flate's internal htmlData struct, with
// Go-specific types replaced by plain strings and the chroma stylesheet
// included so the frontend can inject it once per page load.
type DiffResult struct {
	// PRNumber is the forge PR number this diff describes.
	PRNumber int `json:"prNumber"`
	// HeadSHA is the git SHA of the PR head commit that was diffed.
	// The frontend displays it and uses it to detect stale cached diffs.
	HeadSHA string `json:"headSha"`

	// Summary counts changed/added/removed resources for the topbar pills.
	Summary DiffSummary `json:"summary"`

	// Impact is the blast-radius banner — the headline signal a rendered diff
	// gives that a raw file diff cannot (e.g. a two-line tag bump that removes
	// 50 resources).
	Impact Impact `json:"impact"`

	// Images lists container-image tag/digest changes across the rendered
	// workloads (flate's `diff images`) — usually the single most useful line
	// in a GitOps review: what actually gets deployed.
	Images []ImageChange `json:"images"`

	// Failures lists the objects flate could not render on either side of the
	// diff (orchestrator.Result.Failed: failed and dependency-blocked
	// Kustomizations, HelmReleases and sources), each labelled with the side it
	// failed on, plus a RenderIncomplete entry for each side whose render flate
	// could not finish. A PR that breaks templating surfaces here, before
	// merge, instead of failing in-cluster. A parent that failed on a side has
	// its changes, and those of everything under it, withheld from the diff
	// (see Withheld).
	Failures []RenderFailure `json:"failures"`

	// Withheld is the number of producing parents (HelmReleases/Kustomizations)
	// whose changes were left out of the diff because a side could not render
	// them (the parent, or one above it, failed, was blocked, suspended or
	// skipped there, so its resources would otherwise read as wholesale
	// additions or removals) and that Failures does not already list. A parent
	// can be withheld while this is 0: a failed Kustomization with no products,
	// which Failures lists.
	Withheld int `json:"withheld,omitempty"`

	// RenderedParents counts, on the side that rendered more, the producing
	// parents with rendered output plus those that failed. A parent blocked
	// behind a failure never ran, so it does not count. Render memory scales
	// with it, whatever the diff shows, so the queue classifies the PR's next
	// render by it (see store.sweeping); it is persisted with the result for
	// that, and the SPA never needs it.
	RenderedParents int `json:"renderedParents,omitempty"`

	// Warnings are heuristic flags over the rendered diff (data-loss, privilege,
	// RBAC, availability). Advisory by default (LevelCaution → a neutral check);
	// a LevelBlocking warning escalates the check to a failure. Every heuristic
	// rule is a caution; only the deterministic image-not-found finding (an
	// image the registry lacks, so the change cannot deploy) blocks.
	Warnings []Warning `json:"warnings"`

	// Routine is true when every changed resource differs only in container
	// image references and/or chart-version metadata (the helm.sh/chart /
	// app.kubernetes.io/version labels and Flux source version refs), with no
	// warnings and no render failures — i.e. an ordinary image/chart-version
	// bump. It is a property of the diff's *shape*, not a safety verdict:
	// konflate does not inspect what the new image does at runtime.
	Routine bool `json:"routine"`

	// ChromaCSS is the combined light+dark chroma stylesheet. Injected
	// once into a <style> tag on first diff load. Subsequent resource
	// selections do not re-inject it. Contains both .chroma.light and
	// .chroma.dark scoped rules so a single class toggle on <body> switches
	// the syntax highlight theme.
	ChromaCSS string `json:"chromaCss"`

	// Tree is the sidebar navigation: one entry per producing Flux object
	// (HelmRelease / Kustomization), each containing its changed Kinds,
	// each Kind containing its changed resources.
	Tree []DiffTreeParent `json:"tree"`

	// Resources holds every changed/added/removed resource. The tree items
	// reference resources by ID; the frontend fetches the matching Resource
	// from this slice when a tree leaf is selected.
	Resources []DiffResource `json:"resources"`

	// Truncated is the number of changed resources omitted because the diff
	// exceeded the render cap (KONFLATE_MAX_DIFF_RESOURCES) — a bound on the
	// memory and payload a single pathological/sweeping PR can cost. 0 means the
	// diff is complete. Summary and Impact still reflect the true totals; only
	// the per-resource render set is capped, so the UI warns the review is
	// partial.
	Truncated int `json:"truncated,omitempty"`
}

// DiffSummary carries the three counts shown in the topbar.
type DiffSummary struct {
	Changed int `json:"changed"`
	Added   int `json:"added"`
	Removed int `json:"removed"`
}

// Impact is the blast-radius summary rendered as a banner above the diff.
type Impact struct {
	Resources  int      `json:"resources"`  // total changed + added + removed
	Parents    int      `json:"parents"`    // distinct HelmReleases/Kustomizations touched
	Namespaces []string `json:"namespaces"` // namespaces with any change, sorted
	CRDs       int      `json:"crds"`       // CustomResourceDefinitions added/removed/changed
}

// ImageChange is one container-image reference that changed between the
// merge-base and head renders. From == "" means newly introduced; To == ""
// means removed.
type ImageChange struct {
	Name string `json:"name"` // image repository, e.g. "ghcr.io/rook/ceph"
	// From / To are the old and new versions: a tag, a bare digest, or, for a
	// digest-pinned reference, "tag@sha256:…" with both kept ("" when added /
	// removed). TagOf strips the digest half.
	From string   `json:"from"`
	To   string   `json:"to"`
	Refs []string `json:"refs"` // resources referencing it, "Kind ns/name"
	// Upstream is the registry's verdict on To, stamped by image verification
	// (KONFLATE_VERIFY_IMAGES). Empty — and omitted from the JSON — when To was
	// not checked: verification is off, the PR is a fork (never dialed), the
	// image was removed (no To), or the registry gave no definitive answer
	// (auth/network/timeout). Consumers must treat empty as "unverified", not
	// "present".
	Upstream ImageUpstream `json:"upstream,omitempty"`
}

// ImageUpstream is an image reference's registry existence as determined by
// image verification. A string type so the JSON contract (and the TypeScript
// union) stays the plain value.
type ImageUpstream string

const (
	// ImageFound: the registry served a manifest for the reference.
	ImageFound ImageUpstream = "found"
	// ImageMissing: the registry definitively reported the reference absent —
	// the image would ImagePullBackOff in-cluster. Raises an image-not-found
	// blocker (LevelBlocking).
	ImageMissing ImageUpstream = "missing"
)

// RenderFailure is an object flate could not render on one or both sides of
// the diff, or a side whose render flate could not finish (Parent ==
// RenderIncomplete).
type RenderFailure struct {
	Parent  string `json:"parent"`  // the failed object, "Kind ns/name"; RenderIncomplete for an unfinished render
	Message string `json:"message"` // flate's error; the head side's when both sides failed
	// Side is where the object failed. It is empty on a RenderIncomplete
	// entry, whose Message names the side when flate's error does, and on a
	// persisted diff that records no side.
	Side FailureSide `json:"side,omitempty"`
}

// FailureSide is the comparison side a render failure occurred on.
type FailureSide string

const (
	SideBase FailureSide = "base" // only on the merge-base
	SideHead FailureSide = "head" // only on the PR head
	SideBoth FailureSide = "both" // on both sides
)

// RenderIncomplete is the Parent of a failure that reports a side whose render
// flate could not finish.
const RenderIncomplete = "render incomplete"

// Level is a warning's severity tier. It is a string type so the JSON contract
// (and the generated TypeScript union) stays the plain value.
type Level string

const (
	// LevelCaution is advisory: the reviewer should look, but it does not block —
	// cautions map the PR's check to a neutral conclusion (see checkConclusion).
	// Every heuristic diff flag is a caution today.
	LevelCaution Level = "caution"
	// LevelBlocking escalates the PR's check to a failing conclusion — for a
	// finding that means the change would not deploy. Emitted by image-not-found
	// (a head-side image reference the registry definitively lacks); heuristic
	// lint rules stay at LevelCaution.
	LevelBlocking Level = "blocking"
)

// Warning is one heuristic flag over the rendered diff. Rule is a stable machine
// id (e.g. "removed-statefulset", "privileged", "rbac-widened", "replicas-zero").
type Warning struct {
	Level    Level  `json:"level"`
	Rule     string `json:"rule"`
	Resource string `json:"resource"` // "Kind ns/name" the warning concerns
	Detail   string `json:"detail"`   // human-readable explanation
}

// TagOf strips the digest from a digest-pinned image version ("1.2.3@sha256:…"
// → "1.2.3"); a bare tag or bare digest passes through unchanged.
func TagOf(version string) string {
	tag, _, _ := strings.Cut(version, "@")
	return tag
}

// WarningsByLevel returns the subset of ws at the given severity level,
// preserving order — used to render each tier in its own summary block and to
// count the per-tier [Signals].
func WarningsByLevel(ws []Warning, l Level) []Warning {
	out := make([]Warning, 0, len(ws))
	for _, w := range ws {
		if w.Level == l {
			out = append(out, w)
		}
	}
	return out
}

// DiffTreeParent is the top level of the sidebar tree: a Flux object
// (HelmRelease or Kustomization) and the kinds it produced that changed.
// Label example: "HelmRelease rook-ceph/rook-ceph"
// or "Kustomization rook-ceph/app (kubernetes/apps/rook-ceph/app)".
type DiffTreeParent struct {
	Label string         `json:"label"`
	Kinds []DiffTreeKind `json:"kinds"`
}

// DiffTreeKind groups resources by Kubernetes kind within a parent.
// Kind example: "ClusterRole", "Deployment".
type DiffTreeKind struct {
	Kind  string         `json:"kind"`
	Items []DiffTreeItem `json:"items"`
}

// DiffTreeItem is one leaf in the sidebar tree. ID references the matching
// DiffResource in DiffResult.Resources. Name is the ns/name label shown in
// the tree. Add and Del are the line-change counts shown as "+N -N" badges.
type DiffTreeItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // "changed" | "added" | "removed"
	Add    int    `json:"add"`
	Del    int    `json:"del"`
}

// DiffResource is one changed/added/removed Kubernetes resource, with both
// unified and side-by-side row sets pre-computed by the server. The frontend
// renders whichever set the current view toggle selects.
type DiffResource struct {
	// ID is the tree-leaf anchor, e.g. "r12". Stable within one DiffResult.
	ID string `json:"id"`
	// Title is the display heading, e.g. "Deployment rook-ceph/rook-ceph".
	Title string `json:"title"`
	// Kind is the Kubernetes kind, used for grouping in the tree.
	Kind string `json:"kind"`
	// Name is the namespace/name label, e.g. "rook-ceph/rook-ceph".
	Name string `json:"name"`
	// Parent is the producing Flux object label, same as DiffTreeParent.Label.
	Parent string `json:"parent"`
	// Status is "changed", "added", or "removed".
	Status string `json:"status"`
	// Add and Del are total changed-line counts for the tree badge.
	Add int `json:"add"`
	Del int `json:"del"`

	// Unified holds the rows for the single-column unified diff view.
	Unified []UnifiedRow `json:"unified"`
	// Side holds the rows for the two-column side-by-side diff view.
	Side []SideRow `json:"side"`
}

// UnifiedRow is one row in the single-column unified diff view.
//
// If Hunk is true this is a fold-separator row; all other fields except Fold
// and Count are empty. Clicking the separator expands the hidden context rows
// that share the same Fold id.
//
// If Folded is true this is a hidden context row that belongs to gap Fold; the
// frontend hides it until the expander is clicked.
//
// An ordinary visible row has Hunk=false, Folded=false.
type UnifiedRow struct {
	// Hunk marks a fold-separator (expander) row.
	Hunk bool `json:"hunk,omitempty"`
	// Folded marks a context row hidden behind the nearest expander.
	Folded bool `json:"folded,omitempty"`
	// Fold is the resource-local gap id shared by the expander and all
	// hidden rows belonging to the same gap, e.g. "g2".
	Fold string `json:"fold,omitempty"`
	// Count is the number of hidden lines, shown in the expander label.
	// Only non-zero on expander rows (Hunk=true).
	Count int `json:"count,omitempty"`

	// Kind is the row type: "ctx", "add", or "del".
	Kind string `json:"kind,omitempty"`
	// OldNo is the 1-based line number in the base file (0 = no number).
	OldNo int `json:"oldNo,omitempty"`
	// NewNo is the 1-based line number in the head file (0 = no number).
	NewNo int `json:"newNo,omitempty"`
	// HTML is a chroma-highlighted, HTML-escaped code span. The frontend
	// must set container.innerHTML (not textContent) for the spans to
	// render — but only because the content is server-produced chroma
	// output, which HTML-escapes all token text. See package doc note.
	HTML string `json:"html,omitempty"`
}

// SideRow is one row in the two-column side-by-side diff view.
//
// Hunk and Folded follow the same semantics as UnifiedRow.
type SideRow struct {
	Hunk   bool   `json:"hunk,omitempty"`
	Folded bool   `json:"folded,omitempty"`
	Fold   string `json:"fold,omitempty"`
	Count  int    `json:"count,omitempty"`

	Left  SideCell `json:"left"`
	Right SideCell `json:"right"`
}

// SideCell is one half of a SideRow.
type SideCell struct {
	// Kind is "ctx", "add", "del", or "blank" (absent line — shown as hatch).
	Kind string `json:"kind"`
	// No is the 1-based line number (0 = no number, i.e. blank cells).
	No int `json:"no,omitempty"`
	// HTML is a chroma-highlighted, HTML-escaped code span (see UnifiedRow.HTML).
	HTML string `json:"html,omitempty"`
}
