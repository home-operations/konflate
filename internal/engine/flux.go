package engine

import (
	"strings"

	"github.com/home-operations/flate/pkg/manifest"

	"github.com/home-operations/konflate/internal/diff"
)

// parentInfos indexes the suspend/prune facts of each producing
// Kustomization/HelmRelease by the same "Kind ns/name" label the diff changes
// carry as Parent. It reads the KS/HR documents in the rendered manifests
// first — a Kustomization/HelmRelease is itself a rendered resource of
// whatever produced it — then fills parents no rendered document covers from
// the paired selection's Objects: flate keeps an unchanged Kustomization's
// full spec there (suspend, prune), and a HelmRelease's suspend. Order: base
// Objects, base docs, head Objects, head docs, so the head side (the
// post-merge truth) wins, the base side fills in parents the PR removes (so a
// removal's prune semantics still resolve), and a rendered document wins over
// its catalog form. A parent in neither stays Found=false, and the
// parent-aware rules stay quiet.
func parentInfos(base, head side) map[string]diff.ParentInfo {
	out := map[string]diff.ParentInfo{}
	for _, s := range []side{base, head} {
		for _, obj := range s.objects {
			switch o := obj.(type) {
			case *manifest.Kustomization:
				out[parentLabel(o.Named())] = diff.ParentInfo{Found: true, IsKustomization: true, Suspended: o.Suspend, Prune: o.Prune}
			case *manifest.HelmRelease:
				out[parentLabel(o.Named())] = diff.ParentInfo{Found: true, Suspended: o.Suspend}
			}
		}
		for _, docs := range s.manifests {
			for _, doc := range docs {
				kind, _ := doc["kind"].(string)
				if kind != "Kustomization" && kind != "HelmRelease" {
					continue
				}
				apiVersion, _ := doc["apiVersion"].(string)
				if !strings.Contains(apiVersion, "toolkit.fluxcd.io") {
					continue
				}
				meta, _ := doc["metadata"].(map[string]any)
				name, _ := meta["name"].(string)
				if name == "" {
					continue
				}
				ns, _ := meta["namespace"].(string)
				spec, _ := doc["spec"].(map[string]any)
				suspended, _ := spec["suspend"].(bool)
				prune, _ := spec["prune"].(bool)
				out[parentLabel(manifest.NamedResource{Kind: kind, Namespace: ns, Name: name})] = diff.ParentInfo{
					Found:           true,
					IsKustomization: kind == "Kustomization",
					Suspended:       suspended,
					Prune:           prune,
				}
			}
		}
	}
	return out
}
