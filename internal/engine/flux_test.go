package engine

import (
	"testing"

	"github.com/home-operations/flate/pkg/manifest"

	"github.com/home-operations/konflate/internal/diff"
)

// TestParentInfos covers the Flux parent index the lint rules consume: docs
// are found across both manifest sets, the head side wins for parents present
// on both (the post-merge truth), the base side fills in removed parents,
// non-Flux lookalikes are excluded, and the selection's Objects fill parents
// no rendered document covers, behind any document of the same side.
func TestParentInfos(t *testing.T) {
	t.Parallel()
	ks := func(name string, suspend, prune bool, apiVersion string) map[string]any {
		return map[string]any{
			"apiVersion": apiVersion,
			"kind":       "Kustomization",
			"metadata":   map[string]any{"name": name, "namespace": "flux-system"},
			"spec":       map[string]any{"suspend": suspend, "prune": prune},
		}
	}
	hr := func(name string, suspend bool) map[string]any {
		return map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata":   map[string]any{"name": name, "namespace": "media"},
			"spec":       map[string]any{"suspend": suspend},
		}
	}
	// object parses a doc into the typed form a selection's Objects carry.
	object := func(doc map[string]any) manifest.BaseManifest {
		t.Helper()
		doc = manifest.DeepCopyMap(doc)
		spec := doc["spec"].(map[string]any)
		spec["interval"] = "1h"
		if doc["kind"] == "Kustomization" {
			spec["path"] = "./x"
			spec["sourceRef"] = map[string]any{"kind": "GitRepository", "name": "flux-system"}
		} else {
			spec["chart"] = map[string]any{"spec": map[string]any{
				"chart": "x", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "x"},
			}}
		}
		parsed, err := manifest.ParseDoc(doc, manifest.ParseDocOptions{})
		if err != nil {
			t.Fatalf("ParseDoc: %v", err)
		}
		return parsed.Object
	}
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "flux-system", Name: "root"}

	base := side{
		manifests: map[manifest.NamedResource][]map[string]any{
			parent: {
				ks("apps", false, true, "kustomize.toolkit.fluxcd.io/v1"),  // suspend flips on head
				ks("gone", false, false, "kustomize.toolkit.fluxcd.io/v1"), // removed by the PR: base fills in
				hr("plex", false),
			},
		},
		objects: []manifest.BaseManifest{
			object(ks("catalog-base", false, false, "kustomize.toolkit.fluxcd.io/v1")), // head Object wins
		},
	}
	head := side{
		manifests: map[manifest.NamedResource][]map[string]any{
			parent: {
				ks("apps", true, true, "kustomize.toolkit.fluxcd.io/v1"), // head wins: suspended post-merge
				hr("plex", false),
				ks("argo-lookalike", true, true, "example.io/v1"), // wrong API group: excluded
			},
		},
		objects: []manifest.BaseManifest{
			object(ks("apps", false, false, "kustomize.toolkit.fluxcd.io/v1")),       // a same-side doc wins over it
			object(ks("unchanged", true, true, "kustomize.toolkit.fluxcd.io/v1")),    // no doc: Object fills in
			object(ks("catalog-base", true, true, "kustomize.toolkit.fluxcd.io/v1")), // head wins over base
			object(hr("sonarr", true)), // HelmRelease suspend from its Object
		},
	}

	got := parentInfos(base, head)

	cases := []struct {
		label string
		want  diff.ParentInfo
	}{
		{"Kustomization flux-system/apps", diff.ParentInfo{Found: true, IsKustomization: true, Suspended: true, Prune: true}},
		{"Kustomization flux-system/gone", diff.ParentInfo{Found: true, IsKustomization: true}},
		{"HelmRelease media/plex", diff.ParentInfo{Found: true}},
		{"Kustomization flux-system/unchanged", diff.ParentInfo{Found: true, IsKustomization: true, Suspended: true, Prune: true}},
		{"Kustomization flux-system/catalog-base", diff.ParentInfo{Found: true, IsKustomization: true, Suspended: true, Prune: true}},
		{"HelmRelease media/sonarr", diff.ParentInfo{Found: true, Suspended: true}},
		{"Kustomization flux-system/argo-lookalike", diff.ParentInfo{}}, // non-Flux lookalike excluded
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if g := got[tc.label]; g != tc.want {
				t.Errorf("parentInfos[%q] = %+v, want %+v", tc.label, g, tc.want)
			}
		})
	}
}
