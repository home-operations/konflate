// Package engine turns a pull request into a rendered diff. The flate-backed
// implementation clones the repo, renders the Flux cluster at both the
// merge-base and the head with flate, pairs the two render outputs into a set
// of resource-level changes, and hands them to the diff renderer.
//
// The server depends on the [Engine] interface (not the concrete type) so it
// can be exercised with a fake; the pairing and image-extraction logic is pure
// and unit-tested directly, the render path is covered offline by diffTrees
// fixture tests, and the clone by the env-gated integration test.
package engine

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/home-operations/flate/pkg/manifest"
	"github.com/home-operations/flate/pkg/orchestrator"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/config"
	"github.com/home-operations/konflate/internal/diff"
	"github.com/home-operations/konflate/internal/gitclone"
)

// Engine renders a pull request into a structured diff.
type Engine interface {
	Diff(ctx context.Context, pr api.PR) (api.DiffResult, error)
}

// flateEngine is the production Engine: a persistent git mirror + two flate
// renders.
type flateEngine struct {
	clusterPath string
	// selfURLs is the repo's own remote URL(s). flate aliases a
	// self-referential GitRepository (a cluster that pulls itself) to the
	// extracted tree only when its spec.url matches one of these — the
	// trees carry no .git for flate to read remotes from.
	selfURLs []string
	cacheDir string
	// mirror is the persistent bare clone of the repo; each diff fetches the
	// base/head refs into it incrementally instead of re-cloning.
	mirror *gitclone.Mirror
	// pullHeadRef maps a PR number to the forge's server-side pull head ref
	// (refs/pull/N/head; refs/merge-requests/N/head on GitLab). The mirror fetches
	// the head from this ref rather than the head branch, so cross-repo (fork) PRs
	// — whose branch lives in the contributor's repo — still resolve.
	pullHeadRef func(number int) string

	// flate render tuning, resolved from config once (see internal/config). The
	// source retry defaults to flate's own CLI values; the reconcile
	// concurrency is bounded so a fan-out PR can't oversubscribe.
	concurrency      int
	sourceRetry      orchestrator.RetryConfig
	diffTimeout      time.Duration
	maxDiffResources int
	// kubeVersion overrides .Capabilities.KubeVersion for every chart rendered;
	// empty leaves helm's bundled version (see config.KubeVersion).
	kubeVersion string
	// helmAPIVersions extends .Capabilities.APIVersions for every chart
	// rendered; empty leaves helm's built-in set (see config.HelmAPIVersions).
	helmAPIVersions string
	// restrictEgress turns on flate's SSRF egress guard for source fetches (see
	// config.EgressRestricted): on by default while rendering untrusted fork PRs.
	restrictEgress bool
	// supply is the operator's reference-only objects, handed to every render
	// (see config.Supply). flate copies each document before using it, so
	// concurrent renders share the slice.
	supply []orchestrator.SuppliedDocument

	// trimFailed records that the last attempt to discard flate's store
	// failed, so a failure that repeats on every render (a store that is a
	// mount point or a symlink) is logged once rather than per render.
	trimFailed atomic.Bool
}

// New builds the production Engine from config. gitToken authenticates the
// renderer's clone/fetch with the same forge identity as the API client (a PAT or
// a GitHub App installation token; see provider.GitTokenSource) — nil clones
// anonymously, for public repositories only. It reads the supply files (see
// config.Supply) once, so an unreadable or invalid one is a startup error.
func New(ctx context.Context, cfg *config.Config, gitToken gitclone.TokenFunc) (Engine, error) {
	supply, err := loadSupply(ctx, cfg.Supply)
	if err != nil {
		return nil, err
	}
	if len(supply) > 0 {
		slog.Info("loaded supplied objects", "count", len(supply), "paths", cfg.Supply)
	}
	conc := cfg.RenderConcurrency
	if conc <= 0 {
		conc = runtime.NumCPU() * 4 // flate's default for I/O-bound reconcile work
	}
	return &flateEngine{
		clusterPath: cfg.ClusterPath,
		selfURLs:    []string{cfg.Forge.CloneURL()},
		cacheDir:    cfg.CacheDir,
		// The bare mirror is repo-specific, so it hangs off the per-repo subtree
		// (RepoCacheDir), not the shared CacheDir — otherwise a CacheDir volume
		// shared across different-repo instances would cross-fetch. flate's
		// content-addressed source cache (see renderCfg) stays on CacheDir and is
		// shared.
		mirror:      gitclone.NewMirror(cfg.RepoCacheDir, cfg.CloneDir, cfg.Forge.CloneURL(), gitToken, cfg.FetchTimeout),
		pullHeadRef: cfg.Forge.PullHeadRef,
		concurrency: conc,
		sourceRetry: orchestrator.RetryConfig{
			Attempts: cfg.SourceRetryAttempts,
			MinWait:  200 * time.Millisecond,
			MaxWait:  3 * time.Second,
			Jitter:   0.1,
		},
		diffTimeout:      cfg.DiffTimeout,
		maxDiffResources: cfg.MaxDiffResources,
		kubeVersion:      cfg.KubeVersion,
		helmAPIVersions:  cfg.HelmAPIVersions,
		restrictEgress:   cfg.EgressRestricted(),
		supply:           supply,
	}, nil
}

// Diff clones the PR, renders both sides with flate, and builds the diff. The
// whole operation is bounded by diffTimeout (when set) so one PR can't hold a
// render slot indefinitely — the deadline flows into the git fetch and both
// flate renders via ctx.
func (e *flateEngine) Diff(ctx context.Context, pr api.PR) (api.DiffResult, error) {
	if e.diffTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.diffTimeout)
		defer cancel()
	}

	clone, err := e.mirror.Trees(ctx, e.pullHeadRef(pr.Number), pr.BaseRef)
	if err != nil {
		return api.DiffResult{}, fmt.Errorf("engine: clone PR #%d: %w", pr.Number, err)
	}
	defer clone.Cleanup()
	return e.diffTrees(ctx, clone.BaseDir, clone.HeadDir, pr)
}

// diffTrees renders a cloned base/head pair and builds the diff; Diff's
// clone-free core, so a test can drive the real render path against fixture
// trees.
func (e *flateEngine) diffTrees(ctx context.Context, baseDir, headDir string, pr api.PR) (_ api.DiffResult, err error) {
	// flate's RenderTrees owns the two-sided render: given a base and a head
	// tree of the same cluster it detects the files that differ between them
	// and reconciles each side changed-only (only resources whose source files
	// differ, plus the dependency closure flate computes — not the whole
	// cluster, the dominant cold-start cost saver), sharing one source cache
	// so the head render reuses the base render's fetched charts / OCI layers /
	// git sources, concurrently.
	//
	// Each side is a Tree of its extracted repo root (RepoRoot — the anchor
	// repo-root-relative spec.path values resolve against) and the cluster's
	// Flux entry point within it (Path = root + clusterPath). Passing the root
	// explicitly is what makes clusterPath work: the trees have no .git, so
	// flate can't infer the root, and a repo-root-relative spec.path
	// (./kubernetes/...) would otherwise double under the entry-point subdir.
	// selfURLs lets a self-referential GitRepository alias to the tree. The
	// tree IDs name the comparison side; the run's results are sorted by
	// cluster and side and looked up per side (see collectSide) after
	// clusterIDs has confirmed the entry point holds a single cluster.
	//
	// Per flate's contract the returned err is advisory: a side is incomplete
	// only on a fatal discovery/bootstrap error, whereas per-resource
	// reconcile failures, and non-resource errors such as a scheduler that did
	// not converge, leave it complete. Resource failures ARE the diff's render
	// failures and the rest become render-incomplete failures (see
	// diffFailures); neither aborts the whole diff (a PR that breaks a
	// chart is exactly the one a reviewer needs to see). renderUsable gates on
	// that.
	run, err := orchestrator.RenderTrees(ctx, []orchestrator.Tree{
		{
			ID:       manifest.TreeID{Cluster: ".", Side: manifest.TreeBase},
			RepoRoot: baseDir, Path: joinPath(baseDir, e.clusterPath), SelfURLs: e.selfURLs,
		},
		{
			ID:       manifest.TreeID{Cluster: ".", Side: manifest.TreeHead},
			RepoRoot: headDir, Path: joinPath(headDir, e.clusterPath), SelfURLs: e.selfURLs,
		},
	}, e.renderCfg())
	if run == nil {
		return api.DiffResult{}, fmt.Errorf("engine: render PR #%d: %w", pr.Number, err)
	}
	// The run lends its documents and objects until Close, so it stays open
	// until the diff below has copied everything it keeps. Closing it also
	// releases flate's store, which is when it can be trimmed.
	defer func() {
		closeErr := run.Close()
		e.trimRenderCache()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("engine: close the render of PR #%d: %w", pr.Number, closeErr))
		}
	}()
	if !renderUsable(run.Results, err) {
		return api.DiffResult{}, fmt.Errorf("engine: render PR #%d: %w", pr.Number, err)
	}
	if clusters := clusterIDs(run.Results); len(clusters) > 1 {
		return api.DiffResult{}, fmt.Errorf(
			"engine: render PR #%d: cluster path %q holds %d clusters (%s); set KONFLATE_CLUSTER_PATH to one cluster's directory",
			pr.Number, e.clusterPath, len(clusters), strings.Join(clusters, ", "))
	}
	base, head := collectSide(run.Results, manifest.TreeBase), collectSide(run.Results, manifest.TreeHead)
	remaining, selErr := selectPair(run, &base, &head)
	if selErr != nil {
		return api.DiffResult{}, fmt.Errorf("engine: render PR #%d: %w", pr.Number, selErr)
	}
	// err holds RenderTrees' advisory error until diff.Render below reuses it.
	failures := diffFailures(err, remaining, base, head)
	markUnfinished(incompleteRenders(err, remaining, base, head), &base, &head)

	// A parent (HelmRelease/Kustomization) whose render failed on a side, and
	// everything under it, produced nothing on that side, so pairing it against
	// the other side reads as a wholesale add/remove of all its resources — a
	// transient OCI/source timeout looking like "deleted every CRD" (with false
	// data-loss cautions). Surface the failure, but withhold those parents'
	// output on both sides (and the cautions/image diffs derived from it) so a
	// timeout can't masquerade as a deletion — see withheldParents. A parent
	// rendered on one side only as an unchanged prerequisite pairs as nothing
	// too — see unchangedParents.
	withheld, unchanged := withheldParents(base, head), unchangedParents(base, head)
	shownBase, shownHead := dropParents(base.manifests, withheld, unchanged), dropParents(head.manifests, withheld, unchanged)
	changes := pairChanges(shownBase, shownHead)
	result, err := diff.Render(diff.RenderInput{
		PRNumber:     pr.Number,
		HeadSHA:      pr.HeadSHA,
		Changes:      changes,
		Images:       imageChanges(changes),
		Failures:     failures,
		MaxResources: e.maxDiffResources,
		// Flux-semantic parent facts (suspend/prune) for the lint rules, from the
		// rendered documents and the selection's objects — see parentInfos.
		Parents: parentInfos(base, head),
	})
	if err != nil {
		return api.DiffResult{}, err
	}
	result.Withheld = withheldCount(withheld, unchanged, base, head, failures)
	result.RenderedParents = renderedParents(base, head)

	// The engine-derived cautions come from the flate run itself, which only
	// the engine holds: suspended or skipped parents whose output is withheld,
	// a parent this PR removes that surviving resources still dependOn,
	// HelmReleases whose values the bumped chart no longer defines (flate's
	// WarnStaleValues), newly stranded by this PR, and SOPS-encrypted values
	// whose ciphertext changed, which the diff shows only as sopsToken — see
	// each helper.
	appendEngineWarnings(&result,
		withheldWarnings(withheld, unchanged, base, head, failures),
		danglingDependsOn(removedParents(base, head, withheld), dependsOnGraph(fluxObjects(head.objects))),
		staleValues(base.warnings, head.warnings),
		sopsChanged(shownBase, shownHead))
	return result, nil
}

// trimRenderCache discards flate's on-disk store once its index outgrows
// renderStoreIndexLimit (see discardOversizedStore). While any render, in this
// process or another sharing the cache dir, holds the store it does nothing;
// the last render to release the store trims it. The discarded store is
// deleted in the background. It takes no context, as it is the render's
// cleanup: it runs after a cancelled or timed-out render too.
func (e *flateEngine) trimRenderCache() {
	trash, indexBytes, err := discardOversizedStore(e.cacheDir, renderStoreIndexLimit)
	switch {
	case err != nil:
		if e.trimFailed.CompareAndSwap(false, true) {
			slog.Warn("discarding flate's oversized cache failed; repeats are not logged until it succeeds",
				"dir", e.cacheDir, "index_bytes", indexBytes, "error", err)
		}
	case trash != "":
		e.trimFailed.Store(false)
		slog.Info("discarded flate cache", "dir", e.cacheDir, "index_bytes", indexBytes, "limit_bytes", renderStoreIndexLimit)
		go removeDiscardedStore(trash, slog.Default())
	default:
		slog.Debug("flate cache index", "dir", e.cacheDir, "index_bytes", indexBytes, "limit_bytes", renderStoreIndexLimit)
	}
}

// renderUsable reports whether a RenderTrees outcome yields a diff worth
// returning. flate's err is advisory (see RenderTrees), so this gates on what's
// actually usable rather than on err being nil:
//   - A run that is not Complete (or has no Result) failed fatally in
//     discovery/bootstrap — that side never rendered, so there is no diff to
//     show. A run flate marks Absent is the exception: it stands in for a
//     cluster present on only one side and carries an empty Result by design.
//   - A cancelled or timed-out context (konflate's DiffTimeout) left the render
//     incomplete: resources that never reconciled would read as missing, so a
//     partial diff would mislead.
//   - Otherwise a non-nil err is per-resource failures, which Result.Failed
//     lists (see renderFailures), or a non-resource error such as a scheduler
//     that did not converge, which diffFailures reports; either way the
//     run is usable, so proceed.
func renderUsable(runs []orchestrator.Rendered, err error) bool {
	if len(runs) == 0 {
		return false
	}
	for _, run := range runs {
		if run.Result == nil || (!run.Complete && !run.Absent) {
			return false
		}
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// clusterIDs returns the distinct clusters the runs cover, sorted. flate
// expands a tree into one run per cluster it discovers under the entry point
// (a repo root holding several clusters); konflate renders one cluster per
// instance and its parent labels carry no cluster, so same-named parents from
// two clusters (every cluster has a flux-system Kustomization) would collide
// in the diff. Diff rejects that case and points at KONFLATE_CLUSTER_PATH.
func clusterIDs(runs []orchestrator.Rendered) []string {
	out := make([]string, 0, len(runs))
	for _, run := range runs {
		out = append(out, string(run.ID.Cluster))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// side is one comparison side's render outcome: flate's raw reporting snapshot
// for the tree, plus the paired selection's evidence about it (filled by
// selectPair).
type side struct {
	// manifests is the raw reporting snapshot keyed by producing parent: one
	// entry per parent that emitted at least one document on this side (the
	// zero NamedResource for a nil parent). flate renders changed-only, so a
	// parent outside the change, or one that failed, was suspended or sits
	// under one that did, is absent, and an unchanged prerequisite can be
	// present on one side only; absence alone is not removal (see
	// withheldParents, unchangedParents, removedParents).
	manifests map[manifest.NamedResource][]map[string]any
	failed    map[manifest.NamedResource]orchestrator.StatusInfo // Result.Failed: failed and dependency-blocked objects
	warnings  []manifest.Warning
	err       error // Rendered.Err: this side's advisory error, nil when clean
	// unfinished is set when flate could not finish this side's render (see
	// incompleteRenders and markUnfinished).
	unfinished bool
	// producer maps each Runnable document this side emitted to the parent
	// that emitted it — the producer tree the withholding and removal walks
	// climb.
	producer    map[manifest.NamedResource]manifest.NamedResource
	objects     []manifest.BaseManifest                            // paired Selection.Objects (borrowed until Close)
	statuses    map[manifest.NamedResource]orchestrator.StatusInfo // paired Selection.Statuses
	unavailable map[manifest.NamedResource]orchestrator.StatusInfo // paired Selection.Unavailable
}

// collectSide gathers the run of one comparison side (one per side once
// clusterIDs has ruled out a multi-cluster expansion). A producer edge is
// keyed by the raw document's identity, which normalization does not change;
// a later batch overwrites an earlier one, deterministically since flate
// sorts the batches.
func collectSide(runs []orchestrator.Rendered, which manifest.TreeSide) side {
	out := side{
		manifests: map[manifest.NamedResource][]map[string]any{},
		failed:    map[manifest.NamedResource]orchestrator.StatusInfo{},
		producer:  map[manifest.NamedResource]manifest.NamedResource{},
	}
	for _, run := range runs {
		if run.ID.Side != which {
			continue
		}
		for _, batch := range run.Result.Manifests {
			var parent manifest.NamedResource
			if batch.Parent != nil {
				parent = batch.Parent.Named()
			}
			out.manifests[parent] = append(out.manifests[parent], batch.Documents...)
			for _, doc := range batch.Documents {
				if id := manifest.DocIdentity(doc); id.KindInfo().Runnable {
					out.producer[id] = parent
				}
			}
		}
		maps.Copy(out.failed, run.Result.Failed)
		out.warnings = append(out.warnings, run.Result.Warnings...)
		out.err = run.Err
	}
	return out
}

// renderCfg is the flate render tuning shared by both sides of a
// RenderTrees comparison (RepoRoot / Path / SelfURLs are set from the
// per-side Tree). Two settings harden it for a tool that may be exposed:
//   - AllowMissingKinds: Secret lets public/token-less renders proceed
//     without the cluster's real secrets (a missing auth or valuesFrom Secret
//     becomes a skip rather than a failure). flate never decrypts SOPS
//     ciphertext (an encrypted valuesFrom or substituteFrom key is
//     unreadable), and cleartext Secret data never reaches a response
//     regardless: konflate's own redact (see pairChanges) replaces every
//     Secret data/stringData value on the diff path.
//   - GitDepth bounds GitRepository source clones to a shallow single commit.
//     A PR can declare an arbitrary GitRepository source, and konflate may
//     watch a repo it doesn't own; without a depth cap a hostile or huge source
//     would clone its full history (disk/CPU exhaustion). Matches flate's own
//     CLI default; commit-pinned refs still full-clone as flate requires.
//
// HelmOptions carries only the capability overrides (see config.KubeVersion
// and config.HelmAPIVersions); the skip-* knobs stay off, since a reviewer
// needs every rendered resource.
//
// Supply carries the operator's reference-only objects (see config.Supply):
// flate resolves references against them but never emits them, and both sides
// get the same set, so they never appear in a diff themselves.
//
// CacheDir roots flate's content-addressed source cache (fetched charts,
// OCI layers, git sources, persisted renders) on the operator-mounted volume
// so it survives restarts. flate opens the cache per RenderTrees call and
// concurrent diffs share one open owner, so the head render reuses what the
// base render fetched and a second PR reuses what the first did. It stays
// closed between diffs, which is when trimRenderCache can discard it. Part of
// the store is keyed on the tree paths, which is why the mirror reuses a fixed
// set of work directories.
func (e *flateEngine) renderCfg() orchestrator.Config {
	return orchestrator.Config{
		CacheDir:          e.cacheDir,
		AllowMissingKinds: []string{manifest.KindSecret},
		Supply:            e.supply,
		GitDepth:          1,
		HelmOptions:       orchestrator.HelmOptions{KubeVersion: e.kubeVersion, APIVersions: e.helmAPIVersions},
		Concurrency:       e.concurrency,
		SourceRetry:       e.sourceRetry,
		RestrictEgress:    e.restrictEgress,
	}
}

func joinPath(dir, sub string) string {
	if sub == "" {
		return dir
	}
	return dir + "/" + sub
}

// stripAttrs are the label/annotation keys removed from both sides before
// pairing: chart and checksum metadata whose values rotate on every chart bump
// and only duplicate the version or content change shown elsewhere. A trailing
// slash matches a prefix.
var stripAttrs = []string{"helm.sh/chart", "checksum/", "app.kubernetes.io/version", "chart"}

// pairChanges diffs two flate render outputs (each keyed by producing
// parent) into konflate's resource-level changes. Each document is paired
// with the document of the same identity under the same parent on the other
// side — so a resource moved between parents reads as a removal plus an
// addition, and a Deployment from one HelmRelease never matches the
// same-named Deployment of another. Both sides are compared on normalized
// copies (see normalize); the "helm.sh/chart" label is captured first, since
// normalization strips it. A later document shadows an earlier one of the
// same identity under one parent. Identity is exact, so a resource whose name
// carries a kustomize generator hash reads as a removal plus an addition when
// its content changes. The result is sorted by parent then identity.
//
// Identity is read from the rendered document, not the normalized copy:
// normalize changes an identity field only when SOPS encrypted it, and
// pairing on sopsToken would collapse every such document under a parent into
// one. A change is labelled with the normalized identity, which holds no
// ciphertext.
//
// Equality is typed (reflect.DeepEqual over the normalized values), not byte
// equality, so a pair differing only by Go type — replicas: 3 (int) vs 3.0
// (float64) — survives as "changed" even though it marshals to the same YAML.
// diff.Render collapses those type-only no-ops after marshaling, so they
// don't show as empty changed resources.
func pairChanges(base, head map[manifest.NamedResource][]map[string]any) []diff.Change {
	type key struct{ parent, resource manifest.NamedResource }
	pairs := map[key]*diff.Change{}
	for i, side := range [...]map[manifest.NamedResource][]map[string]any{base, head} {
		for parent, docs := range side {
			for _, doc := range docs {
				normalized := normalize(doc)
				k := key{parent: parent, resource: manifest.DocIdentity(doc)}
				c := pairs[k]
				if c == nil {
					id := manifest.DocIdentity(normalized)
					c = &diff.Change{Kind: id.Kind, Namespace: id.Namespace, Name: id.Name}
					pairs[k] = c
				}
				if i == 0 {
					c.Old, c.OldChart = normalized, chartLabel(doc)
				} else {
					c.New, c.NewChart = normalized, chartLabel(doc)
				}
			}
		}
	}
	keys := slices.SortedFunc(maps.Keys(pairs), func(a, b key) int {
		return cmp.Or(a.parent.Compare(b.parent), a.resource.Compare(b.resource))
	})
	out := make([]diff.Change, 0, len(keys))
	for _, k := range keys {
		c := pairs[k]
		switch {
		case c.Old == nil:
			c.Status = "added"
		case c.New == nil:
			c.Status = "removed"
		case reflect.DeepEqual(c.Old, c.New):
			continue
		default:
			c.Status = "changed"
		}
		c.Parent = parentLabel(k.parent)
		out = append(out, *c)
	}
	return out
}

// normalize returns the copy of a rendered document that pairChanges
// compares: stripAttrs removed, SOPS metadata removed, ConfigMap binaryData
// summarized, and konflate's secret/cert/ciphertext scrub (redact) applied.
// The copy also detaches the change from the document flate lends for the
// lifetime of the run.
func normalize(doc map[string]any) map[string]any {
	c := manifest.DeepCopyMap(doc)
	manifest.StripResourceAttributes(c, stripAttrs)
	stripSOPSMetadata(c)
	if manifest.DocKind(c) == manifest.KindConfigMap {
		if binaryData, ok := c["binaryData"].(map[string]any); ok {
			for k, v := range binaryData {
				binaryData[k] = binaryDataSummary(v)
			}
		}
	}
	redact(c)
	return c
}

// stripSOPSMetadata deletes a top-level sops block that is SOPS metadata: a
// map with a non-empty mac string, as SOPS writes it (kustomize-controller
// also keys on the mac). Flux decrypts a document of any kind that carries
// one (unless decryption is off for it) and then applies it without the
// block, but flate removes it only from core Secrets and ConfigMaps; left in,
// its mac and lastmodified change on every sops edit.
func stripSOPSMetadata(m map[string]any) {
	if sops, ok := m["sops"].(map[string]any); ok {
		if mac, _ := sops["mac"].(string); mac != "" {
			delete(m, "sops")
		}
	}
}

// binaryDataSummary replaces a ConfigMap binaryData value with its size and a
// content hash, so a changed blob still reads as a change without the diff
// carrying the base64 payload. SOPS ciphertext in it, raw (SOPS encrypted the
// base64 text, so the value is not itself base64) or base64-wrapped (a chart's
// b64enc of an encrypted value), is replaced by sopsToken before hashing, so a
// re-encryption reads as unchanged while a change to the rest of the blob
// still shows; a value that is nothing but ciphertext is sopsToken itself.
func binaryDataSummary(v any) string {
	s, ok := v.(string)
	if !ok {
		return "<redacted binary data>"
	}
	if redacted, ok := redactCiphertext(s); ok {
		if redacted == sopsToken {
			return sopsToken
		}
		s = redacted
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return fmt.Sprintf("<redacted binary data: %d base64 chars sha256:%s>", len(s), manifest.SHA256Hex([]byte(s))[:16])
	}
	if sopsCiphertext.Match(decoded) {
		decoded = sopsCiphertext.ReplaceAllLiteral(decoded, []byte(sopsToken))
		if string(decoded) == sopsToken {
			return sopsToken
		}
	}
	return fmt.Sprintf("<redacted binary data: %d bytes sha256:%s>", len(decoded), manifest.SHA256Hex(decoded)[:16])
}

// chartLabel returns a document's "helm.sh/chart" label ("<name>-<version>"),
// or "" when absent.
func chartLabel(doc map[string]any) string {
	meta, _ := doc["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	chart, _ := labels["helm.sh/chart"].(string)
	return chart
}

// unionKeys returns the deduplicated keys present across the given maps.
func unionKeys[K comparable, V any](ms ...map[K]V) []K {
	set := make(map[K]struct{})
	for _, m := range ms {
		for k := range m {
			set[k] = struct{}{}
		}
	}
	out := make([]K, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	return out
}

// redact is the secret/cert/ciphertext scrub normalize applies last. Every
// scrub runs on the deep copy before the equality check so it never reads as
// a change (nor reaches a response):
//
//   - Secret data/stringData values — opaque and often render-random or
//     sensitive; whether keys were added/removed still shows. This is the
//     load-bearing scrub: flate removes only SOPS metadata from a Secret
//     (manifest.SanitizeDocument), so cleartext Secret values flow through
//     the render and are redacted here.
//   - PEM cert/key material anywhere (a chart-minted TLS cert, a CRD/
//     webhook caBundle injected at render time) — different on every
//     render, and flate leaves what a chart renders into output as it is.
//   - SOPS ciphertext anywhere — flate keeps it verbatim in every kind, and
//     renders a chart from encrypted HelmRelease values as they are, so it
//     also lands inside chart output (see sopsToken).
func redact(m map[string]any) {
	if manifest.DocKind(m) == manifest.KindSecret {
		redactSecretValues(m)
	}
	redactStrings(m)
}

// redactSecretValues replaces every data / stringData value with a constant
// placeholder. A Secret's values are never the review signal — whether keys
// were added, removed, or renamed still shows, but the opaque (and often
// render-random or sensitive) value itself is suppressed. This also means a
// chart-generated credential that rotates every render no longer reads as a
// change, and no secret value is ever surfaced in the UI regardless of origin.
func redactSecretValues(m map[string]any) {
	for _, field := range [...]string{"data", "stringData"} {
		if kv, ok := m[field].(map[string]any); ok {
			for k := range kv {
				kv[k] = "<redacted>"
			}
		}
	}
}

// redactStrings walks the manifest and collapses any PEM certificate or key
// (verbatim or base64-wrapped) to a stable token, and any SOPS ciphertext to
// sopsToken. Cert material outside Secrets — a CRD's
// spec.conversion.webhook.clientConfig.caBundle, a webhook configuration's
// caBundle, an APIService's caBundle — is injected at render time
// (cert-manager ca-injector, or Helm genSignedCert) and differs on every
// render, so a verbatim diff is pure noise on any PR that re-renders the chart.
func redactStrings(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			t[k] = redactStrings(val)
		}
	case []any:
		for i, val := range t {
			t[i] = redactStrings(val)
		}
	case string:
		if token, ok := certToken(t); ok {
			return token
		}
		if redacted, ok := redactCiphertext(t); ok {
			return redacted
		}
	}
	return v
}

// sopsToken stands in for SOPS ciphertext. konflate holds no key to decrypt
// it, and a fresh sops encrypt or a data-key rotation re-encrypts every value
// under a new key and IV, so the ciphertext changes with no plaintext change.
// One constant token (no hash, size or type) keeps a re-encryption out of the
// diff, but it can't tell an edit from a re-encryption, so the diff shows
// neither; sopsChanged names the values whose ciphertext changed instead.
// SOPS never encrypts map keys, so an added or removed key still shows.
const sopsToken = "<sops-encrypted>"

// sopsCiphertext matches one value as SOPS (aes/cipher.go) frames it. The
// base64-only character classes end a match at its own closing bracket, so
// ciphertext embedded in a larger string (a chart template interpolating an
// encrypted value) is replaced in place and the rest of the string kept.
var sopsCiphertext = regexp.MustCompile(`ENC\[AES256_GCM,data:[A-Za-z0-9+/=]*,iv:[A-Za-z0-9+/=]+,tag:[A-Za-z0-9+/=]+,type:[a-z]+\]`)

// sopsCiphertextPrefix opens every SOPS ciphertext value; a string without it
// holds none, so checking for it spares the common case the regexp.
const sopsCiphertextPrefix = "ENC[AES256_GCM,"

// redactCiphertext returns s with every SOPS ciphertext value replaced by
// sopsToken, and whether s held any.
func redactCiphertext(s string) (string, bool) {
	if !strings.Contains(s, sopsCiphertextPrefix) {
		return s, false
	}
	redacted := sopsCiphertext.ReplaceAllLiteralString(s, sopsToken)
	return redacted, redacted != s
}

// certToken returns a stable placeholder for a PEM cert/key string (raw or
// base64-wrapped), and whether s was one. The cheap prefix guards keep the
// common case — a string that is neither — from paying for a base64 decode.
func certToken(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(trimmed, "-----BEGIN "):
		return pemToken(trimmed)
	case strings.HasPrefix(trimmed, "LS0tLS1"): // base64 of "-----B…"
		if dec, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
			return pemToken(strings.TrimSpace(string(dec)))
		}
	}
	return "", false
}

// pemToken maps a "-----BEGIN <type>-----" header to a human token. The body is
// deliberately discarded: two certs for the same subject still differ byte-for-
// byte every render, so only the kind of material is worth showing.
func pemToken(pem string) (string, bool) {
	header, _, ok := strings.Cut(pem, "\n")
	if !ok {
		header = pem
	}
	switch {
	case !strings.HasPrefix(header, "-----BEGIN "):
		return "", false
	case strings.Contains(header, "PRIVATE KEY"):
		return "<private key>", true
	case strings.Contains(header, "CERTIFICATE REQUEST"):
		return "<certificate request>", true
	case strings.Contains(header, "CERTIFICATE"):
		return "<certificate>", true
	case strings.Contains(header, "PUBLIC KEY"):
		return "<public key>", true
	}
	return "", false
}

// sopsChanged returns a sops-changed caution for each resource whose
// SOPS-encrypted values carry different ciphertext on the two sides. The diff
// shows every such value as sopsToken, which can't tell an edit from a
// re-encryption, so the caution names the values instead. Documents pair as
// in pairChanges, and the top-level SOPS metadata is not a value (see
// stripSOPSMetadata). A ConfigMap's base64-wrapped binaryData ciphertext is
// decoded first, as binaryDataSummary decodes it. A Secret's data and
// stringData are skipped, since those values are redacted whether encrypted
// or not, and so is a value on one side only, which the diff already shows.
func sopsChanged(base, head map[manifest.NamedResource][]map[string]any) []api.Warning {
	type key struct{ parent, resource manifest.NamedResource }
	index := func(side map[manifest.NamedResource][]map[string]any) map[key]map[string]any {
		out := map[key]map[string]any{}
		for parent, docs := range side {
			for _, doc := range docs {
				out[key{parent, manifest.DocIdentity(doc)}] = doc
			}
		}
		return out
	}
	heads := index(head)
	byResource := map[string][]string{}
	for k, baseDoc := range index(base) {
		headDoc, ok := heads[k]
		if !ok {
			continue
		}
		baseDoc, headDoc = maps.Clone(baseDoc), maps.Clone(headDoc)
		for _, doc := range []map[string]any{baseDoc, headDoc} {
			stripSOPSMetadata(doc)
			switch k.resource.Kind {
			case manifest.KindSecret:
				delete(doc, "data")
				delete(doc, "stringData")
			case manifest.KindConfigMap:
				decodeCiphertextBinaryData(doc)
			}
		}
		if paths := changedCiphertext(baseDoc, headDoc); len(paths) > 0 {
			label, _ := redactCiphertext(parentLabel(k.resource))
			byResource[label] = append(byResource[label], paths...)
		}
	}
	if len(byResource) == 0 {
		return nil
	}
	out := make([]api.Warning, 0, len(byResource))
	for _, label := range slices.Sorted(maps.Keys(byResource)) {
		paths := slices.Compact(slices.Sorted(slices.Values(byResource[label])))
		pronoun := "them"
		if len(paths) == 1 {
			pronoun = "it"
		}
		out = append(out, api.Warning{
			Level:    api.LevelCaution,
			Rule:     "sops-changed",
			Resource: label,
			Detail: fmt.Sprintf("SOPS-encrypted %s changed; konflate can't decrypt %s, so an edit and a re-encryption look the same",
				listPaths(paths), pronoun),
		})
	}
	return out
}

// decodeCiphertextBinaryData replaces each binaryData value of doc that is
// base64-wrapped SOPS ciphertext (a chart's b64enc of an encrypted value) with
// its decoded text, so changedCiphertext sees the ciphertext binaryDataSummary
// hides. It replaces the binaryData map rather than writing into it, as doc
// shares it with the rendered document.
func decodeCiphertextBinaryData(doc map[string]any) {
	binaryData, ok := doc["binaryData"].(map[string]any)
	if !ok {
		return
	}
	decoded := maps.Clone(binaryData)
	for key, v := range binaryData {
		s, ok := v.(string)
		if !ok || strings.Contains(s, sopsCiphertextPrefix) {
			continue
		}
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s)); err == nil && sopsCiphertext.Match(b) {
			decoded[key] = string(b)
		}
	}
	doc["binaryData"] = decoded
}

// changedCiphertext returns the path of each string leaf at which a and b
// both hold SOPS ciphertext and the ciphertext differs, relative to a and b:
// map keys are dotted and list indices bracketed (spec.values.hosts[0]). A
// change only to the text around unchanged ciphertext is not one: the diff
// shows it. A path is built only for a match, so the walk allocates nothing
// for a document without changed ciphertext.
func changedCiphertext(a, b any) []string {
	var out []string
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok {
			return nil
		}
		for k, v := range a {
			for _, p := range changedCiphertext(v, b[k]) {
				out = append(out, fieldPath(k, p))
			}
		}
	case []any:
		b, ok := b.([]any)
		if !ok {
			return nil
		}
		for i := range min(len(a), len(b)) {
			for _, p := range changedCiphertext(a[i], b[i]) {
				out = append(out, fieldPath(fmt.Sprintf("[%d]", i), p))
			}
		}
	case string:
		b, ok := b.(string)
		if !ok || a == b || !strings.Contains(a, sopsCiphertextPrefix) || !strings.Contains(b, sopsCiphertextPrefix) {
			return nil
		}
		ca, cb := sopsCiphertext.FindAllString(a, -1), sopsCiphertext.FindAllString(b, -1)
		if len(ca) > 0 && len(cb) > 0 && !slices.Equal(ca, cb) {
			return []string{""}
		}
	}
	return out
}

// fieldPath joins a path segment (a map key or a bracketed list index) to the
// path below it.
func fieldPath(segment, rest string) string {
	switch {
	case rest == "":
		return segment
	case rest[0] == '[':
		return segment + rest
	}
	return segment + "." + rest
}

// listPaths names paths for a sentence ("a", "a and b", "a, b and c"): at
// most five of them, then a count of the rest.
func listPaths(paths []string) string {
	const named = 5
	if len(paths) > named {
		return fmt.Sprintf("%s and %d more", strings.Join(paths[:named], ", "), len(paths)-named)
	}
	if len(paths) == 1 {
		return paths[0]
	}
	return strings.Join(paths[:len(paths)-1], ", ") + " and " + paths[len(paths)-1]
}

// renderFailures converts flate's per-side Result.Failed into the API shape:
// one entry per failed object label, with the side(s) it failed on (a source
// can time out on either), the head message when both failed (the post-merge
// truth), sorted by Parent then Message. konflate also withholds the failed
// parents' output from the diff (see withheldParents), so this list is the
// only place such a parent surfaces. Nil when nothing failed.
func renderFailures(base, head map[manifest.NamedResource]orchestrator.StatusInfo) []api.RenderFailure {
	byParent := map[string]api.RenderFailure{}
	for nr, info := range base {
		label := parentLabel(nr)
		byParent[label] = api.RenderFailure{Parent: label, Message: info.Message, Side: api.SideBase}
	}
	for nr, info := range head {
		label, where := parentLabel(nr), api.SideHead
		if prev, ok := byParent[label]; ok && prev.Side != api.SideHead {
			where = api.SideBoth
		}
		byParent[label] = api.RenderFailure{Parent: label, Message: info.Message, Side: where}
	}
	if len(byParent) == 0 {
		return nil
	}
	out := slices.Collect(maps.Values(byParent))
	slices.SortFunc(out, func(a, b api.RenderFailure) int {
		return cmp.Or(cmp.Compare(a.Parent, b.Parent), cmp.Compare(a.Message, b.Message))
	})
	return out
}

// parentLabel labels a producing parent "Kind namespace/name". It is the
// parent's identity wherever its changes and facts are grouped, so two parents
// must never share one. flate's internal entry Kustomization, the cluster path
// itself, carries a placeholder namespace that NamespacedName leaves out; its
// label puts "./" before the path ("Kustomization ./kubernetes/flux/cluster").
// No real "namespace/name" starts with "./", since a namespace the API server
// accepts starts with a letter or digit; without it, an entry at clusters/prod
// would share the label of a Kustomization prod in namespace clusters. The
// repo root, ".", is no valid object name and stays as it is.
func parentLabel(nr manifest.NamedResource) string {
	name := nr.NamespacedName()
	if nr.Namespace != "" && name == nr.Name && name != "." {
		name = "./" + name
	}
	return nr.Kind + " " + name
}

func resourceLabel(c diff.Change) string {
	return c.Kind + " " + nsName(c.Namespace, c.Name)
}

func nsName(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "/" + name
}
