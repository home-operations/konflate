package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/home-operations/flate/pkg/manifest"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/config"
)

const sharedConfig = `apiVersion: v1
kind: ConfigMap
metadata:
  name: shared-config
  namespace: flux-system
data:
  region: eu
`

const prometheusRepo = `apiVersion: source.toolkit.fluxcd.io/v1
kind: HelmRepository
metadata:
  name: prometheus
  namespace: kube-system
spec:
  url: https://example.test/charts
`

func TestLoadSupply(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		files map[string]string // relative to a temp dir
		links map[string]string // symlink -> target, created after files
		paths []string          // relative to the same dir
		want  []string          // "Kind ns/name @ file#ordinal"
		err   string            // the error contains it
	}{
		{name: "nothing configured"},
		{
			name:  "a multi-document file",
			files: map[string]string{"supply.yaml": sharedConfig + "---\n" + prometheusRepo},
			paths: []string{"supply.yaml"},
			want:  []string{"ConfigMap flux-system/shared-config @ supply.yaml#0", "HelmRepository kube-system/prometheus @ supply.yaml#1"},
		},
		{
			name: "a directory reads its YAML files in name order",
			files: map[string]string{
				"dir/b.yml":         prometheusRepo,
				"dir/a.yaml":        sharedConfig,
				"dir/README.md":     "not yaml: [",
				"dir/.hidden.yaml":  "not yaml: [",
				"dir/sub/deep.yaml": "not yaml: [",
			},
			paths: []string{"dir"},
			want:  []string{"ConfigMap flux-system/shared-config @ dir/a.yaml#0", "HelmRepository kube-system/prometheus @ dir/b.yml#0"},
		},
		{
			name:  "several paths keep their order",
			files: map[string]string{"one.yaml": prometheusRepo, "two.yaml": sharedConfig},
			paths: []string{"one.yaml", "two.yaml"},
			want:  []string{"HelmRepository kube-system/prometheus @ one.yaml#0", "ConfigMap flux-system/shared-config @ two.yaml#0"},
		},
		{
			name:  "an empty file supplies nothing",
			files: map[string]string{"empty.yaml": "# nothing yet\n"},
			paths: []string{"empty.yaml"},
		},
		{
			// The layout the kubelet gives a mounted ConfigMap or Secret: each
			// key links through ..data into a timestamped backing directory.
			name:  "a mounted volume reads each key once, through its link",
			files: map[string]string{"dir/..2026_12_14_09_24_06.123456789/supply.yaml": sharedConfig},
			links: map[string]string{
				"dir/..data":      "..2026_12_14_09_24_06.123456789",
				"dir/supply.yaml": "..data/supply.yaml",
			},
			paths: []string{"dir"},
			want:  []string{"ConfigMap flux-system/shared-config @ dir/supply.yaml#0"},
		},
		{
			name:  "a path that is itself a link to a file",
			files: map[string]string{"real.yaml": sharedConfig},
			links: map[string]string{"link.yaml": "real.yaml"},
			paths: []string{"link.yaml"},
			want:  []string{"ConfigMap flux-system/shared-config @ link.yaml#0"},
		},
		{
			name:  "a dangling link in a directory",
			files: map[string]string{"dir/a.yaml": sharedConfig},
			links: map[string]string{"dir/gone.yaml": "absent.yaml"},
			paths: []string{"dir"},
			err:   "gone.yaml",
		},
		{name: "a missing path", paths: []string{"absent.yaml"}, err: "absent.yaml"},
		{
			name:  "malformed YAML",
			files: map[string]string{"bad.yaml": "kind: [unterminated\n"},
			paths: []string{"bad.yaml"},
			err:   "bad.yaml",
		},
		{
			name:  "a document that is not an object",
			files: map[string]string{"list.yaml": "- a\n- b\n"},
			paths: []string{"list.yaml"},
			err:   "list.yaml",
		},
		{
			name:  "a Kustomize build file, which parses but is no object",
			files: map[string]string{"build.yaml": sharedConfig + "---\napiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nmetadata:\n  name: build\n  namespace: flux-system\n"},
			paths: []string{"build.yaml"},
			err:   "document 2: not a Kubernetes object",
		},
		{
			name:  "an object without a name",
			files: map[string]string{"anon.yaml": sharedConfig + "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  namespace: flux-system\n"},
			paths: []string{"anon.yaml"},
			err:   "document 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for name, content := range tc.files {
				file := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
					t.Fatalf("write: %v", err)
				}
			}
			for link, target := range tc.links {
				if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
			paths := make([]string, len(tc.paths))
			for i, p := range tc.paths {
				paths[i] = filepath.Join(dir, p)
			}

			docs, err := loadSupply(t.Context(), paths)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("loadSupply error = %v, want one containing %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadSupply: %v", err)
			}
			var got []string
			for _, d := range docs {
				id := manifest.DocIdentity(d.Doc)
				rel, err := filepath.Rel(dir, d.InputPath)
				if err != nil {
					t.Fatalf("rel: %v", err)
				}
				got = append(got, id.Kind+" "+id.Namespace+"/"+id.Name+" @ "+filepath.ToSlash(rel)+"#"+string(rune('0'+d.Ordinal)))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("loadSupply = %q, want %q", got, tc.want)
			}
		})
	}
}

// An invalid supply file must stop the engine being built, so konflate fails
// at startup instead of on every render.
func TestNew_Supply(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "supply.yaml")
	if err := os.WriteFile(file, []byte(sharedConfig), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg := &config.Config{Repo: "github://owner/repo", Supply: []string{file}}
	e, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := e.(*flateEngine).renderCfg().Supply; len(got) != 1 {
		t.Errorf("renderCfg().Supply = %d documents, want 1", len(got))
	}

	cfg.Supply = []string{file + ".absent"}
	if _, err := New(t.Context(), cfg, nil); err == nil {
		t.Error("New with a missing supply path = nil error, want a startup failure")
	}
}

// TestDiffTreesSupply renders a Kustomization that substitutes from a
// ConfigMap the repo doesn't define. No t.Parallel: see TestDiffTrees.
func TestDiffTreesSupply(t *testing.T) {
	prepare := func(t *testing.T) (base, head string) {
		base, head = fixtureTrees(t)
		for _, tree := range []string{base, head} {
			edit(t, tree, "root/cluster.yaml", "  path: ./extra\n", "  path: ./extra\n"+
				"  postBuild:\n    substituteFrom:\n      - kind: ConfigMap\n        name: shared-config\n")
			edit(t, tree, "extra/configmap.yaml", `a: "1"`, "a: \"1\"\n  region: ${region}")
		}
		edit(t, head, "extra/configmap.yaml", `a: "1"`, `a: "2"`)
		return base, head
	}
	diff := func(t *testing.T, supply string) api.DiffResult {
		base, head := prepare(t)
		e := &flateEngine{
			clusterPath: "root",
			selfURLs:    []string{"https://example.test/cluster.git"},
			cacheDir:    t.TempDir(),
			concurrency: 4,
			kubeVersion: "v1.34.0",
		}
		if supply != "" {
			file := filepath.Join(t.TempDir(), "supply.yaml")
			if err := os.WriteFile(file, []byte(supply), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			var err error
			if e.supply, err = loadSupply(t.Context(), []string{file}); err != nil {
				t.Fatalf("loadSupply: %v", err)
			}
		}
		got, err := e.diffTrees(t.Context(), base, head, api.PR{Number: 1, HeadSHA: "x"})
		if err != nil {
			t.Fatalf("diffTrees: %v", err)
		}
		return got
	}

	t.Run("without supply the dependency is missing", func(t *testing.T) {
		got := diff(t, "")
		if len(got.Failures) == 0 {
			t.Fatalf("failures = none, want the missing ConfigMap reported; resources = %+v", got.Resources)
		}
		for _, f := range got.Failures {
			if !strings.Contains(f.Message, "ConfigMap/flux-system/shared-config") {
				t.Errorf("failure = %+v, want the missing ConfigMap", f)
			}
		}
	})

	t.Run("a supplied ConfigMap resolves it and stays out of the diff", func(t *testing.T) {
		got := diff(t, sharedConfig)
		if len(got.Failures) != 0 {
			t.Fatalf("failures = %+v, want none", got.Failures)
		}
		changes := make([]string, 0, len(got.Resources))
		for _, r := range got.Resources {
			changes = append(changes, r.Status+" "+r.Kind+" "+r.Name+" < "+r.Parent)
		}
		if want := []string{"changed ConfigMap default/extra < Kustomization flux-system/extra"}; !slices.Equal(changes, want) {
			t.Fatalf("changes = %q, want %q", changes, want)
		}
		var rows strings.Builder
		for _, row := range got.Resources[0].Unified {
			rows.WriteString(row.HTML + "\n")
		}
		if !strings.Contains(rows.String(), "eu") {
			t.Errorf("diff lacks the substituted value:\n%s", rows.String())
		}
	})
}
