package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/home-operations/konflate/internal/api"
)

// fixtureTrees copies testdata/cluster into a fresh base and a fresh head
// tree. The cluster's GitRepository is self-aliased (selfURLs), so every
// source, the local chart included, resolves inside the tree: no network.
func fixtureTrees(t *testing.T) (base, head string) {
	t.Helper()
	var trees [2]string
	for i := range trees {
		trees[i] = t.TempDir()
		if err := os.CopyFS(trees[i], os.DirFS("testdata/cluster")); err != nil {
			t.Fatalf("copy fixture: %v", err)
		}
	}
	return trees[0], trees[1]
}

// edit replaces the one occurrence of old in tree/path with replacement.
func edit(t *testing.T, tree, path, old, replacement string) {
	t.Helper()
	file := filepath.Join(tree, path)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if strings.Count(string(b), old) != 1 {
		t.Fatalf("%s: want exactly one %q", path, old)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(b), old, replacement, 1)), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// write creates tree/path with content.
func write(t *testing.T, tree, path, content string) {
	t.Helper()
	file := filepath.Join(tree, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// entryParent labels the batch of flate's internal entry Kustomization: the
// cluster path, root, behind "./" (see parentLabel).
const entryParent = "Kustomization ./root"

// TestDiffTrees drives the real render path (flate RenderTrees, the paired
// selection, withholding, pairing, diff.Render and the engine cautions)
// against one fixture cluster with small per-case edits: a GitRepository, a
// Kustomization apps holding HelmRelease default/demo (a local chart emitting
// a ConfigMap and a PVC), and a Kustomization extra that dependsOn apps. The
// expectations were observed with flate v0.8.2. No t.Parallel: RenderTrees
// sets flate's process-wide egress guard.
func TestDiffTrees(t *testing.T) {
	breakApps := func(t *testing.T, tree string) {
		edit(t, tree, "apps/kustomization.yaml", "resources: [helmrelease.yaml]", "resources: [helmrelease.yaml, missing.yaml]")
	}
	dropExtraDependsOn := func(t *testing.T, tree string) {
		edit(t, tree, "root/cluster.yaml", "  dependsOn:\n    - name: apps\n", "")
	}
	// addAppsPVC gives KS apps a PersistentVolumeClaim of its own, next to HR
	// demo, so a phantom removal of apps' batch would raise removed-pvc.
	addAppsPVC := func(t *testing.T, trees ...string) {
		for _, tree := range trees {
			edit(t, tree, "apps/helmrelease.yaml", "greeting: hi\n", "greeting: hi\n---\napiVersion: v1\nkind: PersistentVolumeClaim\n"+
				"metadata:\n  name: shared-data\n  namespace: default\nspec:\n  accessModes: [ReadWriteOnce]\n"+
				"  resources:\n    requests:\n      storage: 1Gi\n")
		}
	}
	// encryptGreeting stands in for a SOPS-encrypted greeting: a re-encryption
	// keeps the plaintext and changes the iv.
	encryptGreeting := func(t *testing.T, tree, iv string) {
		edit(t, tree, "apps/helmrelease.yaml", "greeting: hi", "greeting: ENC[AES256_GCM,data:aGk=,iv:"+iv+",tag:dGFn,type:str]")
	}
	// A PR that drops extra's dependsOn on apps and edits extra: flate renders
	// the unchanged apps on the dependsOn side only, as a prerequisite.
	extraOnly := []string{
		"changed ConfigMap default/extra < Kustomization flux-system/extra",
		"changed Kustomization flux-system/extra < " + entryParent,
	}
	type failure struct {
		parent string
		side   api.FailureSide
		prefix string // the message starts with it
	}
	appsFailed := failure{"Kustomization flux-system/apps", "", "kustomize build ./apps: "}
	extraBlocked := failure{"Kustomization flux-system/extra", "", "dependencies failed: Kustomization.kustomize.toolkit.fluxcd.io/flux-system/apps: kustomize build"}
	on := func(f failure, side api.FailureSide) failure { f.side = side; return f }

	cases := []struct {
		name string
		// prepare edits the two copies; swap renders head as the base and base
		// as the head.
		prepare  func(t *testing.T, base, head string)
		swap     bool
		changes  []string // "status Kind ns/name < parent"
		failures []failure
		withheld int
		rendered int      // DiffResult.RenderedParents
		warnings []string // "rule Resource"
	}{
		{
			name:     "values",
			rendered: 2,
			prepare: func(t *testing.T, _, head string) {
				edit(t, head, "apps/helmrelease.yaml", "greeting: hi", "greeting: hello")
			},
			changes: []string{
				"changed ConfigMap default/demo-output < HelmRelease default/demo",
				"changed HelmRelease default/demo < Kustomization flux-system/apps",
			},
		},
		{
			// A re-encryption reads as no change, and the HelmRelease and the chart
			// output that interpolates its value each raise sops-changed.
			name:     "sops-reencrypt",
			rendered: 2,
			prepare: func(t *testing.T, base, head string) {
				encryptGreeting(t, base, "aXYx")
				encryptGreeting(t, head, "aXYy")
			},
			warnings: []string{"sops-changed ConfigMap default/demo-output", "sops-changed HelmRelease default/demo"},
		},
		{
			// The same re-encryption under a KS the PR suspends: its output is
			// withheld, and no sops-changed names anything in it. The changed
			// HelmRelease default/demo renders on base, so it counts as withheld
			// too.
			name:     "sops-suspend-head",
			rendered: 3,
			prepare: func(t *testing.T, base, head string) {
				dropExtraDependsOn(t, base)
				dropExtraDependsOn(t, head)
				encryptGreeting(t, base, "aXYx")
				encryptGreeting(t, head, "aXYy")
				edit(t, head, "root/cluster.yaml", "  path: ./apps\n", "  path: ./apps\n  suspend: true\n")
			},
			changes:  []string{"changed Kustomization flux-system/apps < " + entryParent},
			withheld: 2,
			warnings: []string{"diff-withheld Kustomization flux-system/apps", "suspends Kustomization flux-system/apps"},
		},
		{
			// The failed KS's own output, its blocked dependent's and its child
			// HelmRelease's (unavailable, not failed) are withheld on both sides:
			// no phantom removals, no removed-pvc, no dangling-dependson.
			name:     "break-head",
			rendered: 3,
			prepare: func(t *testing.T, _, head string) {
				breakApps(t, head)
				edit(t, head, "extra/configmap.yaml", `a: "1"`, `a: "2"`)
			},
			failures: []failure{on(appsFailed, api.SideHead), on(extraBlocked, api.SideHead)},
			withheld: 1, // HelmRelease default/demo
		},
		{
			// The same pair reversed: the PR fixes the render. flate withholds the
			// head's restored output too.
			name:     "fix",
			rendered: 3,
			prepare: func(t *testing.T, _, head string) {
				breakApps(t, head)
				edit(t, head, "extra/configmap.yaml", `a: "1"`, `a: "2"`)
			},
			swap:     true,
			failures: []failure{on(appsFailed, api.SideBase), on(extraBlocked, api.SideBase)},
			withheld: 1,
		},
		{
			// A failure the PR does not fix masks the PR's own change under it.
			name:     "pre-existing",
			rendered: 1,
			prepare: func(t *testing.T, base, head string) {
				breakApps(t, base)
				breakApps(t, head)
				edit(t, head, "apps/helmrelease.yaml", "greeting: hi", "greeting: hello")
			},
			failures: []failure{on(appsFailed, api.SideBoth), on(extraBlocked, api.SideBoth)},
		},
		{
			// Suspension reaches konflate only through the paired selection: the
			// KS's output is withheld and disclosed, its own doc change still shows.
			name:     "suspend-head",
			rendered: 2,
			prepare: func(t *testing.T, base, head string) {
				dropExtraDependsOn(t, base)
				dropExtraDependsOn(t, head)
				edit(t, head, "root/cluster.yaml", "  path: ./apps\n", "  path: ./apps\n  suspend: true\n")
			},
			changes:  []string{"changed Kustomization flux-system/apps < " + entryParent},
			withheld: 1,
			warnings: []string{"diff-withheld Kustomization flux-system/apps", "suspends Kustomization flux-system/apps"},
		},
		{
			// apps rendered on base only as extra's prerequisite, and the head
			// reports it Unchanged: its batch pairs as nothing, so no phantom
			// removal of HR demo or the PVC, and no removed-pvc.
			name:     "remove-dependson",
			rendered: 3,
			prepare: func(t *testing.T, base, head string) {
				addAppsPVC(t, base, head)
				dropExtraDependsOn(t, head)
				edit(t, head, "extra/configmap.yaml", `a: "1"`, `a: "2"`)
			},
			changes: extraOnly,
		},
		{
			// The reverse: apps renders on head only. No phantom addition.
			name:     "add-dependson",
			rendered: 3,
			prepare: func(t *testing.T, base, head string) {
				addAppsPVC(t, base, head)
				dropExtraDependsOn(t, head)
				edit(t, head, "extra/configmap.yaml", `a: "1"`, `a: "2"`)
			},
			swap:    true,
			changes: extraOnly,
		},
		{
			// A genuine removal: the entry batch rendered on both sides and the
			// head's lacks KS apps, so everything under it is removed and extra's
			// dependsOn dangles. extra itself is blocked and withheld.
			name:     "remove-ks",
			rendered: 4,
			prepare: func(t *testing.T, _, head string) {
				edit(t, head, "root/cluster.yaml", "---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n"+
					"metadata:\n  name: apps\n  namespace: flux-system\nspec:\n  interval: 10m\n  path: ./apps\n  prune: true\n"+
					"  sourceRef:\n    kind: GitRepository\n    name: flux-system\n", "")
			},
			changes: []string{
				"removed ConfigMap default/demo-output < HelmRelease default/demo",
				"removed HelmRelease default/demo < Kustomization flux-system/apps",
				"removed Kustomization flux-system/apps < " + entryParent,
				"removed PersistentVolumeClaim default/demo-data < HelmRelease default/demo",
			},
			failures: []failure{{
				"Kustomization flux-system/extra", api.SideHead,
				"dependencies failed: Kustomization.kustomize.toolkit.fluxcd.io/flux-system/apps: dependency not found",
			}},
			warnings: []string{"dangling-dependson Kustomization flux-system/apps", "removed-pvc PersistentVolumeClaim default/demo-data"},
		},
		{
			// apps emits HR demo and KS child on base, and nothing on head: flate
			// omits its empty batch, yet it rendered, so both are removed and
			// extra's dependsOn on child dangles.
			name:     "empty-producer",
			rendered: 3,
			prepare: func(t *testing.T, base, head string) {
				for _, tree := range []string{base, head} {
					write(t, tree, "apps/child.yaml", "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n"+
						"metadata:\n  name: child\n  namespace: flux-system\nspec:\n  interval: 10m\n  path: ./child\n  prune: true\n"+
						"  sourceRef:\n    kind: GitRepository\n    name: flux-system\n")
					write(t, tree, "child/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [configmap.yaml]\n")
					write(t, tree, "child/configmap.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: child\n  namespace: default\ndata:\n  a: \"1\"\n")
					edit(t, tree, "root/cluster.yaml", "    - name: apps\n", "    - name: child\n      namespace: default\n")
				}
				edit(t, base, "apps/kustomization.yaml", "resources: [helmrelease.yaml]", "resources: [helmrelease.yaml, child.yaml]")
				edit(t, head, "apps/kustomization.yaml", "resources: [helmrelease.yaml]", "resources: []")
			},
			changes: []string{
				"removed ConfigMap default/child < Kustomization default/child",
				"removed ConfigMap default/demo-output < HelmRelease default/demo",
				"removed HelmRelease default/demo < Kustomization flux-system/apps",
				"removed Kustomization default/child < Kustomization flux-system/apps",
				"removed PersistentVolumeClaim default/demo-data < HelmRelease default/demo",
			},
			failures: []failure{{
				"Kustomization flux-system/extra", api.SideHead,
				"dependencies failed: Kustomization.kustomize.toolkit.fluxcd.io/default/child: dependency not found",
			}},
			warnings: []string{"dangling-dependson Kustomization default/child", "removed-pvc PersistentVolumeClaim default/demo-data"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, head := fixtureTrees(t)
			tc.prepare(t, base, head)
			if tc.swap {
				base, head = head, base
			}
			// An explicit KubeVersion: Helm defaults to 1.20 under testing.Testing().
			// Each case gets its own cache, since flate persists renders there.
			e := &flateEngine{
				clusterPath: "root",
				selfURLs:    []string{"https://example.test/cluster.git"},
				cacheDir:    t.TempDir(),
				concurrency: 4,
				kubeVersion: "v1.34.0",
			}
			got, err := e.diffTrees(t.Context(), base, head, api.PR{Number: 1, HeadSHA: "x"})
			if err != nil {
				t.Fatalf("diffTrees: %v", err)
			}

			changes := make([]string, 0, len(got.Resources))
			for _, r := range got.Resources {
				changes = append(changes, r.Status+" "+r.Kind+" "+r.Name+" < "+r.Parent)
			}
			slices.Sort(changes)
			if !slices.Equal(changes, tc.changes) {
				t.Errorf("changes = %q, want %q", changes, tc.changes)
			}

			if len(got.Failures) != len(tc.failures) {
				t.Errorf("failures = %+v, want %d", got.Failures, len(tc.failures))
			}
			for i, want := range tc.failures {
				if i >= len(got.Failures) {
					break
				}
				f := got.Failures[i]
				if f.Parent != want.parent || f.Side != want.side || !strings.HasPrefix(f.Message, want.prefix) {
					t.Errorf("failure[%d] = %+v, want %s on %q, message starting %q", i, f, want.parent, want.side, want.prefix)
				}
			}

			if got.Withheld != tc.withheld {
				t.Errorf("withheld = %d, want %d", got.Withheld, tc.withheld)
			}
			if got.RenderedParents != tc.rendered {
				t.Errorf("rendered parents = %d, want %d", got.RenderedParents, tc.rendered)
			}

			warnings := make([]string, 0, len(got.Warnings))
			for _, w := range got.Warnings {
				warnings = append(warnings, w.Rule+" "+w.Resource)
			}
			slices.Sort(warnings)
			if !slices.Equal(warnings, tc.warnings) {
				t.Errorf("warnings = %q, want %q", warnings, tc.warnings)
			}
			for _, w := range got.Warnings {
				if w.Rule == "dangling-dependson" && !strings.Contains(w.Detail, "Kustomization flux-system/extra") {
					t.Errorf("dangling-dependson must name the dependent extra: %q", w.Detail)
				}
				if w.Rule == "diff-withheld" && !strings.HasPrefix(w.Detail, "suspended on head") {
					t.Errorf("diff-withheld must say the KS is suspended on head: %q", w.Detail)
				}
			}
			if got.Routine {
				t.Error("no fixture case is a routine image/chart-version bump")
			}
		})
	}
}

// TestDiffTreesEntryParent renders flate's entry at clusters/prod beside a
// real Kustomization prod in namespace clusters with prune: false, the one
// parent whose "namespace/name" matches the entry's path. A removal from the
// entry's own output stays under the entry, so the real Kustomization's
// prune: false raises not-pruned for its own removals only. No t.Parallel:
// RenderTrees sets flate's process-wide egress guard.
func TestDiffTreesEntryParent(t *testing.T) {
	const flux = "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\n" +
		"metadata:\n  name: flux-system\n  namespace: flux-system\n" +
		"spec:\n  url: https://example.test/cluster.git\n  ref:\n    branch: main\n---\n" +
		"apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n" +
		"metadata:\n  name: prod\n  namespace: clusters\n" +
		"spec:\n  interval: 10m\n  path: ./app\n  prune: false\n" +
		"  sourceRef:\n    kind: GitRepository\n    name: flux-system\n    namespace: flux-system\n"
	configMap := func(name string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: default\ndata:\n  a: \"1\"\n"
	}
	// tree writes the cluster: the entry holds flux.yaml and, when entryCM is
	// set, ConfigMap entry-cm; the real Kustomization prod renders app, which
	// holds ConfigMap kept and, when appCM is set, ConfigMap app-cm.
	tree := func(entryCM, appCM bool) string {
		dir := t.TempDir()
		entryResources, appResources := "flux.yaml", "kept.yaml"
		if entryCM {
			entryResources += ", entry-cm.yaml"
		}
		if appCM {
			appResources += ", app-cm.yaml"
		}
		write(t, dir, "clusters/prod/kustomization.yaml", "resources: ["+entryResources+"]\n")
		write(t, dir, "clusters/prod/flux.yaml", flux)
		write(t, dir, "clusters/prod/entry-cm.yaml", configMap("entry-cm"))
		write(t, dir, "app/kustomization.yaml", "resources: ["+appResources+"]\n")
		write(t, dir, "app/kept.yaml", configMap("kept"))
		write(t, dir, "app/app-cm.yaml", configMap("app-cm"))
		return dir
	}
	const (
		entryRemoval = "removed ConfigMap default/entry-cm < Kustomization ./clusters/prod"
		appRemoval   = "removed ConfigMap default/app-cm < Kustomization clusters/prod"
	)

	cases := []struct {
		name         string
		appCMRemoved bool
		changes      []string // "status Kind ns/name < parent"
		notPruned    string   // the not-pruned detail's prefix; empty when none is raised
	}{
		{
			name:    "the entry loses a resource",
			changes: []string{entryRemoval},
		},
		{
			name:         "both lose a resource",
			appCMRemoved: true,
			changes:      []string{appRemoval, entryRemoval},
			notPruned:    "1 removed resource under Kustomization clusters/prod,",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, head := tree(true, true), tree(false, !tc.appCMRemoved)
			e := &flateEngine{
				clusterPath: "clusters/prod",
				selfURLs:    []string{"https://example.test/cluster.git"},
				cacheDir:    t.TempDir(),
				concurrency: 4,
				kubeVersion: "v1.34.0",
			}
			got, err := e.diffTrees(t.Context(), base, head, api.PR{Number: 1, HeadSHA: "x"})
			if err != nil {
				t.Fatalf("diffTrees: %v", err)
			}

			changes := make([]string, 0, len(got.Resources))
			for _, r := range got.Resources {
				changes = append(changes, r.Status+" "+r.Kind+" "+r.Name+" < "+r.Parent)
			}
			slices.Sort(changes)
			if !slices.Equal(changes, tc.changes) {
				t.Errorf("changes = %q, want %q", changes, tc.changes)
			}

			var notPruned []api.Warning
			for _, w := range got.Warnings {
				if w.Rule == "not-pruned" {
					notPruned = append(notPruned, w)
				}
			}
			switch {
			case tc.notPruned == "" && len(notPruned) > 0:
				t.Errorf("not-pruned = %+v, want none", notPruned)
			case tc.notPruned != "" && (len(notPruned) != 1 || !strings.HasPrefix(notPruned[0].Detail, tc.notPruned)):
				t.Errorf("not-pruned = %+v, want one starting %q", notPruned, tc.notPruned)
			}
			if len(got.Warnings) != len(notPruned) {
				t.Errorf("warnings = %+v, want only not-pruned", got.Warnings)
			}
		})
	}
}
