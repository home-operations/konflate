package engine

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-operations/flate/pkg/manifest"
	"github.com/home-operations/flate/pkg/orchestrator"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/config"
	"github.com/home-operations/konflate/internal/diff"
)

// res builds a minimal manifest map with kind + metadata, merging extra fields.
func res(kind, ns, name string, extra map[string]any) map[string]any {
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	m := map[string]any{"kind": kind, "metadata": meta}
	maps.Copy(m, extra)
	return m
}

// The capability overrides are the only HelmOptions konflate sets, and they
// reach flate only through renderCfg — an empty config must leave them unset
// so helm's own bundled capabilities apply.
func TestRenderCfg_HelmCapabilities(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Repo: "github://owner/repo"}
	helmOptions := func() orchestrator.HelmOptions {
		e, err := New(t.Context(), cfg, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return e.(*flateEngine).renderCfg().HelmOptions
	}
	opts := helmOptions()
	if opts.KubeVersion != "" {
		t.Errorf("unset KubeVersion = %q, want empty", opts.KubeVersion)
	}
	if opts.APIVersions != "" {
		t.Errorf("unset APIVersions = %q, want empty", opts.APIVersions)
	}

	cfg.KubeVersion = "v1.33.4"
	cfg.HelmAPIVersions = "resource.k8s.io/v1/DeviceClass"
	opts = helmOptions()
	if opts.KubeVersion != "v1.33.4" {
		t.Errorf("KubeVersion = %q, want v1.33.4", opts.KubeVersion)
	}
	if opts.APIVersions != "resource.k8s.io/v1/DeviceClass" {
		t.Errorf("APIVersions = %q, want resource.k8s.io/v1/DeviceClass", opts.APIVersions)
	}
}

func TestRenderUsable(t *testing.T) {
	t.Parallel()
	// A Complete run rendered (per-resource failures included); one that is
	// not failed fatally in discovery/bootstrap; an Absent run stands in for a
	// cluster the other side lacks.
	ok := orchestrator.Rendered{Complete: true, Result: &orchestrator.Result{}}
	fatal := orchestrator.Rendered{Result: &orchestrator.Result{}}
	absent := orchestrator.Rendered{Absent: true, Result: &orchestrator.Result{}}
	cases := []struct {
		name string
		runs []orchestrator.Rendered
		err  error
		want bool
	}{
		{"clean render", []orchestrator.Rendered{ok, ok}, nil, true},
		// Per-resource reconcile failures are advisory: flate still produced a
		// diff and the failures surface via Failures, so the diff must still
		// render — the regression this guards against.
		{"per-resource failures still usable", []orchestrator.Rendered{ok, ok}, errors.New("reconcile completed with 2 failure(s)"), true},
		// A cluster present on one side only renders against an Absent twin.
		{"absent base side", []orchestrator.Rendered{absent, ok}, nil, true},
		// A fatal discovery/bootstrap error on either side — nothing to show.
		{"fatal base bootstrap", []orchestrator.Rendered{fatal, ok}, errors.New("bootstrap: boom"), false},
		{"fatal head bootstrap", []orchestrator.Rendered{ok, fatal}, errors.New("bootstrap: boom"), false},
		{"input rejected before any tree ran", nil, errors.New("tree path is required"), false},
		// An incomplete render (DiffTimeout / cancellation) would mislead, so a
		// context error aborts even though both sides rendered.
		{"deadline exceeded", []orchestrator.Rendered{ok, ok}, fmt.Errorf("render: %w", context.DeadlineExceeded), false},
		{"canceled", []orchestrator.Rendered{ok, ok}, context.Canceled, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := renderUsable(tc.runs, tc.err); got != tc.want {
				t.Errorf("renderUsable(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestClusterIDs covers the multi-cluster guard: a normal comparison is two
// runs of one cluster, while a repo root holding several clusters expands into
// a run per cluster and side, which Diff rejects.
func TestClusterIDs(t *testing.T) {
	t.Parallel()
	run := func(cluster string, side manifest.TreeSide) orchestrator.Rendered {
		return orchestrator.Rendered{ID: manifest.TreeID{Cluster: manifest.ClusterID(cluster), Side: side}}
	}
	if got := clusterIDs([]orchestrator.Rendered{run(".", manifest.TreeBase), run(".", manifest.TreeHead)}); !slices.Equal(got, []string{"."}) {
		t.Errorf("single cluster = %v, want [.]", got)
	}
	got := clusterIDs([]orchestrator.Rendered{
		run("clusters/prod", manifest.TreeBase), run("clusters/prod", manifest.TreeHead),
		run("clusters/dev", manifest.TreeBase), run("clusters/dev", manifest.TreeHead),
	})
	if !slices.Equal(got, []string{"clusters/dev", "clusters/prod"}) {
		t.Errorf("two clusters = %v, want sorted [clusters/dev clusters/prod]", got)
	}
}

// TestParentLabel covers the parent labels: flate's internal entry
// Kustomization, built here by flate's own constructor, reads as its path
// behind "./" and never shares the label of a real Kustomization.
func TestParentLabel(t *testing.T) {
	t.Parallel()
	entry := func(source manifest.NamedResource, path string) manifest.NamedResource {
		return manifest.NewEntryKustomization(source, path, manifest.NamedResource{}).Named()
	}
	realProd := manifest.NamedResource{Group: manifest.FluxKustomizeDomain, Kind: manifest.KindKustomization, Namespace: "clusters", Name: "prod"}
	entryProd := entry(manifest.BootstrapSourceID, "clusters/prod")
	cases := []struct {
		name string
		nr   manifest.NamedResource
		want string
	}{
		{"a namespaced parent", manifest.NamedResource{Kind: "HelmRelease", Namespace: "default", Name: "demo"}, "HelmRelease default/demo"},
		{"a cluster-scoped parent", manifest.NamedResource{Kind: "ResourceSet", Name: "apps"}, "ResourceSet apps"},
		{"flate's internal entry Kustomization", entry(manifest.BootstrapSourceID, "kubernetes/flux/cluster"), "Kustomization ./kubernetes/flux/cluster"},
		{"an entry at the repo root", entry(manifest.BootstrapSourceID, "."), "Kustomization ."},
		{
			name: "an entry of a non-bootstrap source",
			nr:   entry(manifest.NamedResource{Group: manifest.SourceDomain, Kind: manifest.KindGitRepository, Namespace: "flux-system", Name: "apps"}, "deploy"),
			want: "Kustomization ./source.toolkit.fluxcd.io/GitRepository/flux-system/apps/deploy",
		},
		{"a real Kustomization of an entry's namespace/name", realProd, "Kustomization clusters/prod"},
		{"an entry at a real Kustomization's namespace/name", entryProd, "Kustomization ./clusters/prod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parentLabel(tc.nr); got != tc.want {
				t.Errorf("parentLabel = %q, want %q", got, tc.want)
			}
		})
	}
	pairs := []struct {
		name        string
		entry, real manifest.NamedResource
	}{
		{"an entry at a real Kustomization's namespace/name", entryProd, realProd},
		{
			// parentInfos labels a Kustomization document by its authored
			// metadata, so one without a namespace is labelled by name alone.
			name:  "an entry at a namespace-less Kustomization document's name",
			entry: entry(manifest.BootstrapSourceID, "cluster"),
			real:  manifest.NamedResource{Kind: manifest.KindKustomization, Name: "cluster"},
		},
	}
	for _, p := range pairs {
		t.Run(p.name+" never shares its label", func(t *testing.T) {
			t.Parallel()
			if parentLabel(p.entry) == parentLabel(p.real) {
				t.Errorf("entry %+v and %+v share the label %q", p.entry, p.real, parentLabel(p.real))
			}
		})
	}
}

func TestPairChanges(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "HelmRelease", Namespace: "apps", Name: "app"}

	sameCM := func() map[string]any {
		return res("ConfigMap", "apps", "same", map[string]any{"data": map[string]any{"k": "v"}})
	}

	base := map[manifest.NamedResource][]map[string]any{
		parent: {
			res("Deployment", "apps", "web", map[string]any{"replicas": 3}),
			res("ConfigMap", "apps", "gone", map[string]any{"data": map[string]any{"x": "1"}}),
			sameCM(),
		},
	}
	head := map[manifest.NamedResource][]map[string]any{
		parent: {
			res("Deployment", "apps", "web", map[string]any{"replicas": 5}),
			res("Service", "apps", "svc", nil),
			sameCM(),
		},
	}

	got := pairChanges(base, head)

	// Unchanged ConfigMap "same" is dropped; the rest sort by kind then name.
	if len(got) != 3 {
		t.Fatalf("got %d changes, want 3: %+v", len(got), got)
	}
	want := []struct{ status, kind, name string }{
		{"removed", "ConfigMap", "gone"},
		{"changed", "Deployment", "web"},
		{"added", "Service", "svc"},
	}
	for i, w := range want {
		c := got[i]
		if c.Status != w.status || c.Kind != w.kind || c.Name != w.name {
			t.Errorf("change[%d] = {%s %s %s}, want {%s %s %s}", i, c.Status, c.Kind, c.Name, w.status, w.kind, w.name)
		}
		if c.Parent != "HelmRelease apps/app" {
			t.Errorf("change[%d].Parent = %q", i, c.Parent)
		}
	}
	if got[0].New != nil {
		t.Error("removed change should have nil New")
	}
	if got[2].Old != nil {
		t.Error("added change should have nil Old")
	}
	if got[1].Old["replicas"] != 3 || got[1].New["replicas"] != 5 {
		t.Errorf("changed Deployment old/new replicas = %v/%v, want 3/5", got[1].Old["replicas"], got[1].New["replicas"])
	}
}

// A resource pairs only with its counterpart under the same parent: the same
// identity under another parent is a different resource, so a move between
// parents reads as a removal plus an addition.
func TestPairChanges_PairsWithinParent(t *testing.T) {
	t.Parallel()
	a := manifest.NamedResource{Kind: "HelmRelease", Namespace: "apps", Name: "a"}
	b := manifest.NamedResource{Kind: "HelmRelease", Namespace: "apps", Name: "b"}
	cm := func() map[string]any {
		return res("ConfigMap", "apps", "shared", map[string]any{"data": map[string]any{"k": "v"}})
	}

	got := pairChanges(
		map[manifest.NamedResource][]map[string]any{a: {cm()}},
		map[manifest.NamedResource][]map[string]any{b: {cm()}},
	)
	if len(got) != 2 {
		t.Fatalf("got %d changes, want a removal and an addition: %+v", len(got), got)
	}
	if got[0].Status != "removed" || got[0].Parent != "HelmRelease apps/a" {
		t.Errorf("change[0] = {%s %s}, want removed under HelmRelease apps/a", got[0].Status, got[0].Parent)
	}
	if got[1].Status != "added" || got[1].Parent != "HelmRelease apps/b" {
		t.Errorf("change[1] = {%s %s}, want added under HelmRelease apps/b", got[1].Status, got[1].Parent)
	}
}

// Two documents of one identity under one parent are a render-authoring
// mistake; the later one is the one compared.
func TestPairChanges_LaterDocumentShadows(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	cm := func(v string) map[string]any {
		return res("ConfigMap", "apps", "cfg", map[string]any{"data": map[string]any{"k": v}})
	}
	got := pairChanges(
		map[manifest.NamedResource][]map[string]any{parent: {cm("same")}},
		map[manifest.NamedResource][]map[string]any{parent: {cm("other"), cm("same")}},
	)
	if len(got) != 0 {
		t.Errorf("the later head document equals the base, got %+v", got)
	}
}

// Identity includes the API group, so two kinds that share a name across
// groups are separate resources and never pair with each other.
func TestPairChanges_SeparatesAPIGroups(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	cert := func(apiVersion string) map[string]any {
		return res("Certificate", "apps", "tls", map[string]any{"apiVersion": apiVersion})
	}
	got := pairChanges(
		map[manifest.NamedResource][]map[string]any{parent: {cert("cert-manager.io/v1")}},
		map[manifest.NamedResource][]map[string]any{parent: {cert("networking.internal.knative.dev/v1alpha1")}},
	)
	if len(got) != 2 || got[0].Status == got[1].Status {
		t.Fatalf("got %+v, want one removal and one addition", got)
	}
}

// flate lends the rendered documents for the lifetime of the run, so pairing
// must normalize copies and leave its inputs as they were.
func TestPairChanges_LeavesInputsUntouched(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "HelmRelease", Namespace: "apps", Name: "app"}
	secret := func(v string) map[string]any {
		m := res("Secret", "apps", "creds", map[string]any{"data": map[string]any{"password": v}})
		m["metadata"].(map[string]any)["labels"] = map[string]any{"helm.sh/chart": "app-1.0.0"}
		return m
	}
	base, head := secret("b2xk"), secret("bmV3")
	got := pairChanges(
		map[manifest.NamedResource][]map[string]any{parent: {base}},
		map[manifest.NamedResource][]map[string]any{parent: {head}},
	)
	if len(got) != 0 {
		t.Errorf("a redacted Secret value should not surface, got %+v", got)
	}
	if !reflect.DeepEqual(base, secret("b2xk")) || !reflect.DeepEqual(head, secret("bmV3")) {
		t.Errorf("pairChanges mutated its inputs: base=%v head=%v", base, head)
	}
}

// ConfigMap binaryData is compared by a size-and-hash summary: a changed blob
// still reads as a change, but the payload never reaches the diff.
func TestPairChanges_SummarizesBinaryData(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	cm := func(payload string) map[manifest.NamedResource][]map[string]any {
		return map[manifest.NamedResource][]map[string]any{parent: {
			res("ConfigMap", "apps", "blob", map[string]any{
				"binaryData": map[string]any{"file.bin": base64.StdEncoding.EncodeToString([]byte(payload))},
			}),
		}}
	}

	if got := pairChanges(cm("same"), cm("same")); len(got) != 0 {
		t.Errorf("identical binaryData should not surface, got %+v", got)
	}
	got := pairChanges(cm("old"), cm("new payload"))
	if len(got) != 1 || got[0].Status != "changed" {
		t.Fatalf("changed binaryData should surface as one changed resource, got %+v", got)
	}
	summary, _ := got[0].New["binaryData"].(map[string]any)["file.bin"].(string)
	if !strings.HasPrefix(summary, "<redacted binary data: 11 bytes sha256:") {
		t.Errorf("binaryData summary = %q, want the size and hash of the 11-byte payload", summary)
	}
}

// The chart label is stripped from the compared documents, so its value is
// carried on the change for the chart-version signal.
func TestPairChanges_KeepsChartLabel(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "HelmRelease", Namespace: "x", Name: "x"}
	mk := func(m map[string]any) map[manifest.NamedResource][]map[string]any {
		return map[manifest.NamedResource][]map[string]any{parent: {m}}
	}
	got := pairChanges(
		mk(cmWith(map[string]any{"helm.sh/chart": "x-1.0.0"}, "old")),
		mk(cmWith(map[string]any{"helm.sh/chart": "x-2.0.0"}, "new")),
	)
	if len(got) != 1 || got[0].OldChart != "x-1.0.0" || got[0].NewChart != "x-2.0.0" {
		t.Fatalf("chart labels = %+v, want x-1.0.0 → x-2.0.0 on one change", got)
	}
}

func cmWith(labels map[string]any, data string) map[string]any {
	return map[string]any{
		"kind":     "ConfigMap",
		"metadata": map[string]any{"name": "cfg", "namespace": "default", "labels": labels},
		"data":     map[string]any{"key": data},
	}
}

func TestPairChanges_StripsChartNoise(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "HelmRelease", Namespace: "x", Name: "x"}
	mk := func(m map[string]any) map[manifest.NamedResource][]map[string]any {
		return map[manifest.NamedResource][]map[string]any{parent: {m}}
	}

	// Identical content; only chart-bump labels differ → no change after strip.
	noiseOnly := pairChanges(
		mk(cmWith(map[string]any{"helm.sh/chart": "x-1.0.0", "app.kubernetes.io/version": "1.0.0"}, "same")),
		mk(cmWith(map[string]any{"helm.sh/chart": "x-2.0.0", "app.kubernetes.io/version": "2.0.0"}, "same")),
	)
	if len(noiseOnly) != 0 {
		t.Errorf("chart-noise-only diff should be suppressed, got %d: %+v", len(noiseOnly), noiseOnly)
	}

	// A real change still surfaces even with the noisy labels rotating too.
	real := pairChanges(
		mk(cmWith(map[string]any{"helm.sh/chart": "x-1.0.0"}, "old")),
		mk(cmWith(map[string]any{"helm.sh/chart": "x-2.0.0"}, "new")),
	)
	if len(real) != 1 || real[0].Status != "changed" {
		t.Fatalf("real change should surface as one changed resource, got %+v", real)
	}
}

// A real PEM certificate (self-signed, throwaway) so certToken exercises an
// actual base64-wrapped cert rather than a hand-waved prefix.
const samplePEM = `-----BEGIN CERTIFICATE-----
MIIBhTCCASugAwIBAgIQIRi6zePL6mKjOipn+dNuaTAKBggqhkjOPQQDAjASMRAw
DgYDVQQKEwdBY21lIENvMB4XDTE3MTAyMDE5NDMwNloXDTE4MTAyMDE5NDMwNlow
EjEQMA4GA1UEChMHQWNtZSBDbzBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABD0d
7VNhbWvZLWPuj/RtHFjvtJBEwOkhbN/BnnE8rnZR8+sbwnc/KhCk3FhnpHZnQz7B
5aETbbIgmuvewdjvSBSjYzBhMA4GA1UdDwEB/wQEAwICpDATBgNVHSUEDDAKBggr
BgEFBQcDATAPBgNVHRMBAf8EBTADAQH/MCkGA1UdEQQiMCCCDmxvY2FsaG9zdDo1
NDUzgg4wLjAuMC4wOjg0NDMwggr+8wIwCgYIKoZIzj0EAwIDSAAwRQIhAPb3JT8O
H8FZZjksZ4eXqIw3RkM2QcQ7QXqDjPj9aGiOAiBNqUVxqGqA2pSC8wL8w1y8wP99
xJ5p8c8wKp0Q1pCBkw==
-----END CERTIFICATE-----`

func TestCertToken(t *testing.T) {
	t.Parallel()
	b64 := base64.StdEncoding.EncodeToString([]byte(samplePEM))
	cases := []struct {
		name, in, want string
		ok             bool
	}{
		{"raw cert", samplePEM, "<certificate>", true},
		{"base64 cert", b64, "<certificate>", true},
		{"raw key", "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----", "<private key>", true},
		{"pkcs8 key", "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----", "<private key>", true},
		{"csr", "-----BEGIN CERTIFICATE REQUEST-----\nabc\n-----END CERTIFICATE REQUEST-----", "<certificate request>", true},
		{"public key", "-----BEGIN PUBLIC KEY-----\nabc\n-----END PUBLIC KEY-----", "<public key>", true},
		{"plain string", "just a config value", "", false},
		{"base64 non-pem", base64.StdEncoding.EncodeToString([]byte("hello world not a cert at all")), "", false},
	}
	for _, tt := range cases {
		got, ok := certToken(tt.in)
		if ok != tt.ok || (ok && got != tt.want) {
			t.Errorf("%s: certToken() = (%q,%v), want (%q,%v)", tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

// realSOPSValue is verbatim sops 3.13.3 output (age, throwaway key).
const realSOPSValue = "ENC[AES256_GCM,data:m0iMHtQ=,iv:YA8WngZLiJjQ34hyLZ8N7BQS9G4ehbavz9B7mOX/qRc=,tag:fZuvjt6bc9kcFa22ixt/Gg==,type:str]"

// sopsValue frames a stand-in SOPS ciphertext the way aes/cipher.go does
// (base64 data, a 32-byte IV, a 16-byte tag). seed stands in for one
// encryption's data key and IV, so two seeds model re-encrypting the same
// plaintext.
func sopsValue(seed, typ string) string {
	b64 := func(n int) string {
		return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(seed, n)[:n]))
	}
	return "ENC[AES256_GCM,data:" + b64(6) + ",iv:" + b64(32) + ",tag:" + b64(16) + ",type:" + typ + "]"
}

func TestRedactCiphertext(t *testing.T) {
	t.Parallel()
	v, w := sopsValue("a", "str"), sopsValue("b", "str")
	cases := []struct {
		name, in, want string // want == in: nothing to redact
	}{
		{"sops output", realSOPSValue, sopsToken},
		{"type str", v, sopsToken},
		{"type int", sopsValue("a", "int"), sopsToken},
		{"type float", sopsValue("a", "float"), sopsToken},
		{"type bool", sopsValue("a", "bool"), sopsToken},
		{"type time", sopsValue("a", "time"), sopsToken},
		{"type comment", sopsValue("a", "comment"), sopsToken},
		{"embedded", "greeting=" + v + "\n", "greeting=" + sopsToken + "\n"},
		{"two embedded", "user=" + v + " pass=" + w, "user=" + sopsToken + " pass=" + sopsToken},
		{"lookalike beside ciphertext", "ENC[AES256_GCM, then " + v, "ENC[AES256_GCM, then " + sopsToken},
		{"plain string", "just a config value", "just a config value"},
		{"bare ENC prefix", "ENC[", "ENC["},
		{"cipher prefix only", "ENC[AES256_GCM,", "ENC[AES256_GCM,"},
		{"missing tag", "ENC[AES256_GCM,data:YWJj,iv:YWJj,type:str]", "ENC[AES256_GCM,data:YWJj,iv:YWJj,type:str]"},
		{"unterminated", strings.TrimSuffix(v, "]"), strings.TrimSuffix(v, "]")},
		{"non-base64 data", strings.Replace(v, "data:", "data:not base64!", 1), strings.Replace(v, "data:", "data:not base64!", 1)},
		{"uppercase type", strings.Replace(v, "type:str", "type:STR", 1), strings.Replace(v, "type:str", "type:STR", 1)},
		{"other cipher", strings.Replace(v, "AES256_GCM", "AES128_GCM", 1), strings.Replace(v, "AES256_GCM", "AES128_GCM", 1)},
		{"already redacted", sopsToken, sopsToken},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := redactCiphertext(tt.in)
			if got != tt.want || ok != (tt.want != tt.in) {
				t.Errorf("redactCiphertext(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.want != tt.in)
			}
			if again, ok := redactCiphertext(got); again != got || ok {
				t.Errorf("redactCiphertext is not idempotent: %q then (%q, %v)", got, again, ok)
			}
		})
	}
}

func TestBinaryDataSummary(t *testing.T) {
	t.Parallel()
	hash := func(b string) string { return manifest.SHA256Hex([]byte(b))[:16] }
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	lookalike := "ENC[AES256_GCM,data:...]"
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"sops ciphertext", realSOPSValue, sopsToken},
		{"re-encrypted ciphertext", sopsValue("b", "str"), sopsToken},
		{"base64-wrapped ciphertext", b64(realSOPSValue), sopsToken},
		// The rest of the blob still counts: re-encryption keeps the summary,
		// a change around the ciphertext changes it.
		{"base64-wrapped embedded ciphertext", b64("greeting=" + sopsValue("a", "str") + "\n"), "<redacted binary data: 26 bytes sha256:" + hash("greeting="+sopsToken+"\n") + ">"},
		{"base64-wrapped embedded ciphertext re-encrypted", b64("greeting=" + sopsValue("b", "str") + "\n"), "<redacted binary data: 26 bytes sha256:" + hash("greeting="+sopsToken+"\n") + ">"},
		{"base64-wrapped embedded ciphertext, text changed", b64("greeting=" + sopsValue("a", "str") + "\nport=9090\n"), "<redacted binary data: 36 bytes sha256:" + hash("greeting="+sopsToken+"\nport=9090\n") + ">"},
		{"raw embedded ciphertext", "x" + sopsValue("a", "str"), "<redacted binary data: 17 base64 chars sha256:" + hash("x"+sopsToken) + ">"},
		{"base64-wrapped lookalike", b64(lookalike), "<redacted binary data: 24 bytes sha256:" + hash(lookalike) + ">"},
		{"payload", b64("hello"), "<redacted binary data: 5 bytes sha256:" + hash("hello") + ">"},
		{"not base64", "%%%", "<redacted binary data: 3 base64 chars sha256:" + hash("%%%") + ">"},
		{"not a string", 42, "<redacted binary data>"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := binaryDataSummary(tt.in); got != tt.want {
				t.Errorf("binaryDataSummary(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalize_SOPS(t *testing.T) {
	t.Parallel()
	v := sopsValue("a", "str")
	sopsMeta := func() map[string]any {
		return map[string]any{
			"age":          []any{map[string]any{"recipient": "age1example", "enc": "-----BEGIN AGE ENCRYPTED FILE-----\nYWdl\n-----END AGE ENCRYPTED FILE-----\n"}},
			"lastmodified": "2026-12-08T08:48:57Z",
			"mac":          sopsValue("m", "str"),
			"version":      "3.13.3",
		}
	}
	cases := []struct {
		name     string
		in, want map[string]any
	}{
		{
			"ConfigMap data and binaryData",
			res("ConfigMap", "apps", "cfg", map[string]any{
				"data": map[string]any{
					"greeting": v, "port": sopsValue("a", "int"), "enabled": sopsValue("a", "bool"), "LOG_LEVEL": "info",
				},
				"binaryData": map[string]any{"blob": v},
			}),
			res("ConfigMap", "apps", "cfg", map[string]any{
				"data": map[string]any{
					"greeting": sopsToken, "port": sopsToken, "enabled": sopsToken, "LOG_LEVEL": "info",
				},
				"binaryData": map[string]any{"blob": sopsToken},
			}),
		},
		{
			"HelmRelease values and metadata",
			res("HelmRelease", "apps", "app", map[string]any{
				"spec": map[string]any{"values": map[string]any{
					"greeting": v,
					"replicas": sopsValue("a", "int"),
					"hosts":    []any{sopsValue("a", "str"), "plain.example"},
					"limits":   map[string]any{"ratio": sopsValue("a", "float")},
					"empty":    "",
				}},
				"sops": sopsMeta(),
			}),
			res("HelmRelease", "apps", "app", map[string]any{
				"spec": map[string]any{"values": map[string]any{
					"greeting": sopsToken,
					"replicas": sopsToken,
					"hosts":    []any{sopsToken, "plain.example"},
					"limits":   map[string]any{"ratio": sopsToken},
					"empty":    "",
				}},
			}),
		},
		{
			"chart output embedding ciphertext",
			res("ConfigMap", "apps", "app-output", map[string]any{
				"data": map[string]any{"app.conf": "greeting=" + v + "\nport=8080\n"},
			}),
			res("ConfigMap", "apps", "app-output", map[string]any{
				"data": map[string]any{"app.conf": "greeting=" + sopsToken + "\nport=8080\n"},
			}),
		},
		{
			"Secret values stay redacted",
			res("Secret", "apps", "creds", map[string]any{
				"data":       map[string]any{"password": v},
				"stringData": map[string]any{"token": v},
			}),
			res("Secret", "apps", "creds", map[string]any{
				"data":       map[string]any{"password": "<redacted>"},
				"stringData": map[string]any{"token": "<redacted>"},
			}),
		},
		{
			"sops field with an empty mac is kept",
			res("Widget", "apps", "w", map[string]any{"sops": map[string]any{"provider": "age", "mac": ""}}),
			res("Widget", "apps", "w", map[string]any{"sops": map[string]any{"provider": "age", "mac": ""}}),
		},
		{
			"non-map sops field is kept",
			res("Widget", "apps", "w", map[string]any{"sops": "enabled"}),
			res("Widget", "apps", "w", map[string]any{"sops": "enabled"}),
		},
		{
			"lookalike kept",
			res("ConfigMap", "apps", "docs", map[string]any{
				"data": map[string]any{"note": "sops frames a value as ENC[AES256_GCM,data:...]"},
			}),
			res("ConfigMap", "apps", "docs", map[string]any{
				"data": map[string]any{"note": "sops frames a value as ENC[AES256_GCM,data:...]"},
			}),
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := normalize(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("normalize() = %v, want %v", got, tt.want)
			}
			again := manifest.DeepCopyMap(got)
			stripSOPSMetadata(again)
			redact(again)
			if !reflect.DeepEqual(again, got) {
				t.Errorf("scrubbing twice = %v, want %v", again, got)
			}
		})
	}
}

// Re-encrypting unchanged plaintext gives every value a new data key and IV;
// that must not surface, while a key added under SOPS still does.
func TestPairChanges_SOPSReencryption(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	side := func(seed string, keys ...string) map[manifest.NamedResource][]map[string]any {
		data := map[string]any{"LOG_LEVEL": "info"}
		for _, k := range keys {
			data[k] = sopsValue(seed+k, "str")
		}
		cm := res("ConfigMap", "apps", "cfg", map[string]any{
			"data":       data,
			"binaryData": map[string]any{"blob": sopsValue(seed+"blob", "str")},
		})
		hr := res("HelmRelease", "apps", "app", map[string]any{
			"spec": map[string]any{"values": map[string]any{"replicas": sopsValue(seed, "int")}},
			"sops": map[string]any{"mac": sopsValue(seed+"mac", "str"), "lastmodified": seed},
		})
		return map[manifest.NamedResource][]map[string]any{parent: {cm, hr}}
	}

	if got := pairChanges(side("a", "password"), side("b", "password")); len(got) != 0 {
		t.Errorf("re-encrypting the same plaintext should not surface, got %+v", got)
	}
	got := pairChanges(side("a", "password"), side("b", "password", "api_key"))
	if len(got) != 1 || got[0].Status != "changed" || got[0].Kind != "ConfigMap" {
		t.Fatalf("an added encrypted key should surface as one changed ConfigMap, got %+v", got)
	}
	if v := got[0].New["data"].(map[string]any)["api_key"]; v != sopsToken {
		t.Errorf("added key = %v, want %s", v, sopsToken)
	}
	if _, ok := got[0].Old["data"].(map[string]any)["api_key"]; ok {
		t.Error("added key should be absent from the old side")
	}
}

// A chart that b64encs an encrypted value into binaryData: the diff can't show
// the ciphertext changing, so the caution must name it, while a change to the
// text around unchanged ciphertext shows in the diff and raises none.
func TestSOPSReencryption_WrappedBinaryData(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	side := func(blob string) map[manifest.NamedResource][]map[string]any {
		return map[manifest.NamedResource][]map[string]any{parent: {res("ConfigMap", "apps", "cfg", map[string]any{
			"binaryData": map[string]any{
				"blob":  base64.StdEncoding.EncodeToString([]byte(blob)),
				"plain": base64.StdEncoding.EncodeToString([]byte("unchanged")),
			},
		})}}
	}
	a, b := "greeting="+sopsValue("a", "str")+"\n", "greeting="+sopsValue("b", "str")+"\n"
	around := "greeting=" + sopsValue("a", "str") + "\nport=9090\n"
	caution := api.Warning{
		Level: api.LevelCaution, Rule: "sops-changed", Resource: "ConfigMap apps/cfg",
		Detail: "SOPS-encrypted binaryData.blob changed; konflate can't decrypt it, so an edit and a re-encryption look the same",
	}
	cases := []struct {
		name        string
		base, head  string
		wantChanged bool
		want        []api.Warning
	}{
		{"re-encrypted", a, b, false, []api.Warning{caution}},
		{"text around unchanged ciphertext changed", a, around, true, nil},
		{"identical", a, a, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, head := side(tc.base), side(tc.head)
			if changed := len(pairChanges(base, head)) > 0; changed != tc.wantChanged {
				t.Errorf("pairChanges reports a change = %v, want %v", changed, tc.wantChanged)
			}
			if got := sopsChanged(base, head); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("sopsChanged() = %+v, want %+v", got, tc.want)
			}
			if !reflect.DeepEqual(base, side(tc.base)) || !reflect.DeepEqual(head, side(tc.head)) {
				t.Error("inputs were mutated")
			}
		})
	}
}

// fullyEncrypted is a ConfigMap that SOPS encrypted without an
// encrypted_regex, identity fields included. idSeed stands in for the
// encryption of its identity fields, valueSeed for that of its one value.
func fullyEncrypted(idSeed, valueSeed string) map[string]any {
	return map[string]any{
		"apiVersion": sopsValue(idSeed+"v", "str"),
		"kind":       sopsValue(idSeed+"k", "str"),
		"metadata":   map[string]any{"name": sopsValue(idSeed+"n", "str"), "namespace": sopsValue(idSeed+"s", "str")},
		"data":       map[string]any{"key": sopsValue(valueSeed, "str")},
	}
}

// Fully encrypted documents pair on their ciphertext, so removing one of two
// under a parent still shows, under a label that holds no ciphertext.
func TestPairChanges_EncryptedIdentity(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	got := pairChanges(
		map[manifest.NamedResource][]map[string]any{parent: {fullyEncrypted("a", "a"), fullyEncrypted("b", "b")}},
		map[manifest.NamedResource][]map[string]any{parent: {fullyEncrypted("a", "a")}},
	)
	if len(got) != 1 || got[0].Status != "removed" {
		t.Fatalf("got %+v, want one removal", got)
	}
	if c := got[0]; c.Kind != sopsToken || c.Namespace != sopsToken || c.Name != sopsToken {
		t.Errorf("removal labelled %q %q/%q, want %s for each encrypted field", c.Kind, c.Namespace, c.Name, sopsToken)
	}
}

func TestSOPSChanged(t *testing.T) {
	t.Parallel()
	enc := func(seed, key string) string { return sopsValue(seed+key, "str") }
	cm := func(fields map[string]any) map[string]any { return res("ConfigMap", "apps", "cfg", fields) }
	// hr is a HelmRelease with encrypted values and the SOPS metadata block,
	// encrypted under seed for the given age recipients.
	hr := func(seed string, recipients ...string) map[string]any {
		age := make([]any, 0, len(recipients))
		for _, r := range recipients {
			age = append(age, map[string]any{"recipient": r, "enc": "-----BEGIN AGE ENCRYPTED FILE-----\n" + seed + r + "\n-----END AGE ENCRYPTED FILE-----\n"})
		}
		return res("HelmRelease", "apps", "app", map[string]any{
			"spec": map[string]any{"values": map[string]any{
				"db":       map[string]any{"password": enc(seed, "password")},
				"hosts":    []any{enc(seed, "host"), "plain.example"},
				"note":     "greeting=" + enc(seed, "note"),
				"replicas": 2,
			}},
			"sops": map[string]any{"age": age, "mac": enc(seed, "mac"), "lastmodified": seed},
		})
	}
	many := func(seed string) map[string]any {
		data := map[string]any{}
		for i := range 7 {
			key := fmt.Sprintf("k%d", i+1)
			data[key] = enc(seed, key)
		}
		return cm(map[string]any{"data": data})
	}
	caution := func(resource, detail string) api.Warning {
		return api.Warning{Level: api.LevelCaution, Rule: "sops-changed", Resource: resource, Detail: detail}
	}
	const them = "; konflate can't decrypt them, so an edit and a re-encryption look the same"
	const it = "; konflate can't decrypt it, so an edit and a re-encryption look the same"
	cases := []struct {
		name       string
		base, head []map[string]any
		want       []api.Warning
	}{
		{
			"sops edit of one value",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key"), "port": enc("a", "port"), "LOG_LEVEL": "info"}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("b", "api_key"), "port": enc("a", "port"), "LOG_LEVEL": "info"}})},
			[]api.Warning{caution("ConfigMap apps/cfg", "SOPS-encrypted data.api_key changed"+it)},
		},
		{
			"re-encryption of every value",
			[]map[string]any{cm(map[string]any{
				"data":       map[string]any{"api_key": enc("a", "api_key"), "port": enc("a", "port"), "LOG_LEVEL": "info"},
				"binaryData": map[string]any{"blob": enc("a", "blob")},
			})},
			[]map[string]any{cm(map[string]any{
				"data":       map[string]any{"api_key": enc("b", "api_key"), "port": enc("b", "port"), "LOG_LEVEL": "info"},
				"binaryData": map[string]any{"blob": enc("b", "blob")},
			})},
			[]api.Warning{caution("ConfigMap apps/cfg", "SOPS-encrypted binaryData.blob, data.api_key and data.port changed"+them)},
		},
		{
			"re-encrypted nested values, metadata left out",
			[]map[string]any{hr("a", "age1one")},
			[]map[string]any{hr("b", "age1one")},
			[]api.Warning{caution("HelmRelease apps/app", "SOPS-encrypted spec.values.db.password, spec.values.hosts[0] and spec.values.note changed"+them)},
		},
		{
			"one caution per resource, in label order",
			[]map[string]any{hr("a", "age1one"), cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key")}})},
			[]map[string]any{hr("b", "age1one"), cm(map[string]any{"data": map[string]any{"api_key": enc("b", "api_key")}})},
			[]api.Warning{
				caution("ConfigMap apps/cfg", "SOPS-encrypted data.api_key changed"+it),
				caution("HelmRelease apps/app", "SOPS-encrypted spec.values.db.password, spec.values.hosts[0] and spec.values.note changed"+them),
			},
		},
		{
			"more than five values",
			[]map[string]any{many("a")},
			[]map[string]any{many("b")},
			[]api.Warning{caution("ConfigMap apps/cfg", "SOPS-encrypted data.k1, data.k2, data.k3, data.k4, data.k5 and 2 more changed"+them)},
		},
		{
			"encrypted identity",
			[]map[string]any{fullyEncrypted("a", "a")},
			[]map[string]any{fullyEncrypted("a", "b")},
			[]api.Warning{caution("<sops-encrypted> <sops-encrypted>/<sops-encrypted>", "SOPS-encrypted data.key changed"+it)},
		},
		{"updatekeys changes only the metadata", []map[string]any{hr("a", "age1one")}, []map[string]any{hr("a", "age1one", "age1two")}, nil},
		{
			"Secret values",
			[]map[string]any{res("Secret", "apps", "creds", map[string]any{"stringData": map[string]any{"token": enc("a", "token")}})},
			[]map[string]any{res("Secret", "apps", "creds", map[string]any{"stringData": map[string]any{"token": enc("b", "token")}})},
			nil,
		},
		{
			"plaintext change only",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key"), "LOG_LEVEL": "info"}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key"), "LOG_LEVEL": "debug"}})},
			nil,
		},
		{
			"added and removed keys",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key")}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"token": enc("b", "token")}})},
			nil,
		},
		{
			"ciphertext replaced by plaintext",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key")}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": "plain"}})},
			nil,
		},
		{"resource on one side only", []map[string]any{hr("a", "age1one")}, nil, nil},
		{
			"exactly five values",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"k1": enc("a", "1"), "k2": enc("a", "2"), "k3": enc("a", "3"), "k4": enc("a", "4"), "k5": enc("a", "5")}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"k1": enc("b", "1"), "k2": enc("b", "2"), "k3": enc("b", "3"), "k4": enc("b", "4"), "k5": enc("b", "5")}})},
			[]api.Warning{caution("ConfigMap apps/cfg", "SOPS-encrypted data.k1, data.k2, data.k3, data.k4 and data.k5 changed"+them)},
		},
		{
			"a list that grew, re-encrypted",
			[]map[string]any{cm(map[string]any{"list": []any{enc("a", "0")}})},
			[]map[string]any{cm(map[string]any{"list": []any{enc("b", "0"), enc("b", "1")}})},
			[]api.Warning{caution("ConfigMap apps/cfg", "SOPS-encrypted list[0] changed"+it)},
		},
		{
			"a list that shrank, re-encrypted",
			[]map[string]any{cm(map[string]any{"list": []any{enc("a", "0"), enc("a", "1")}})},
			[]map[string]any{cm(map[string]any{"list": []any{enc("b", "0")}})},
			[]api.Warning{caution("ConfigMap apps/cfg", "SOPS-encrypted list[0] changed"+it)},
		},
		{
			"plaintext replaced by ciphertext",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": "plain"}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"api_key": enc("a", "api_key")}})},
			nil,
		},
		{
			// The diff shows that edit; the ciphertext is unchanged.
			"text around unchanged ciphertext changed",
			[]map[string]any{cm(map[string]any{"data": map[string]any{"url": "https://" + enc("a", "host") + ".example/r?x=1"}})},
			[]map[string]any{cm(map[string]any{"data": map[string]any{"url": "https://" + enc("a", "host") + ".example/r?x=2"}})},
			nil,
		},
		{
			// A Secret's data is redacted anyway; an encrypted annotation is not.
			"Secret with an encrypted annotation",
			[]map[string]any{res("Secret", "apps", "creds", map[string]any{
				"metadata":   map[string]any{"name": "creds", "namespace": "apps", "annotations": map[string]any{"owner": enc("a", "owner")}},
				"stringData": map[string]any{"token": enc("a", "token")},
			})},
			[]map[string]any{res("Secret", "apps", "creds", map[string]any{
				"metadata":   map[string]any{"name": "creds", "namespace": "apps", "annotations": map[string]any{"owner": enc("b", "owner")}},
				"stringData": map[string]any{"token": enc("b", "token")},
			})},
			[]api.Warning{caution("Secret apps/creds", "SOPS-encrypted metadata.annotations.owner changed"+it)},
		},
	}
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	copies := func(docs []map[string]any) []map[string]any {
		out := slices.Clone(docs)
		for i, d := range out {
			out[i] = manifest.DeepCopyMap(d)
		}
		return out
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, head := copies(tc.base), copies(tc.head)
			got := sopsChanged(
				map[manifest.NamedResource][]map[string]any{parent: base},
				map[manifest.NamedResource][]map[string]any{parent: head},
			)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("sopsChanged() = %+v, want %+v", got, tc.want)
			}
			if !reflect.DeepEqual(base, tc.base) || !reflect.DeepEqual(head, tc.head) {
				t.Error("sopsChanged mutated its inputs")
			}
		})
	}
}

// An image bump alone is routine. An encrypted value changed beside it is
// not, although the diff shows that value as unchanged.
func TestSOPSChanged_Routine(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "Kustomization", Namespace: "apps", Name: "app"}
	side := func(tag, passwordSeed string) map[manifest.NamedResource][]map[string]any {
		return map[manifest.NamedResource][]map[string]any{parent: {
			deploy("apps", "web", "ghcr.io/example/web:"+tag),
			res("ConfigMap", "apps", "cfg", map[string]any{"data": map[string]any{
				"password": sopsValue(passwordSeed, "str"),
				"api_key":  sopsValue("k", "str"),
			}}),
		}}
	}
	cases := []struct {
		name         string
		passwordSeed string
		wantRoutine  bool
		wantWarnings int
	}{
		{"image bump only", "a", true, 0},
		{"image bump and an encrypted edit", "b", false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, head := side("1.0.0", "a"), side("1.0.1", tc.passwordSeed)
			changes := pairChanges(base, head)
			result, err := diff.Render(diff.RenderInput{Changes: changes, Images: imageChanges(changes)})
			if err != nil {
				t.Fatalf("diff.Render: %v", err)
			}
			if !result.Routine || len(changes) != 1 {
				t.Fatalf("the diff alone should be one routine image bump, got routine %v over %+v", result.Routine, changes)
			}
			appendEngineWarnings(&result, sopsChanged(base, head))
			if result.Routine != tc.wantRoutine || len(result.Warnings) != tc.wantWarnings {
				t.Errorf("result = routine %v with warnings %+v, want routine %v with %d", result.Routine, result.Warnings, tc.wantRoutine, tc.wantWarnings)
			}
		})
	}
}

func TestPairChanges_SuppressesRenderNoise(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "HelmRelease", Namespace: "x", Name: "x"}
	mk := func(m map[string]any) map[manifest.NamedResource][]map[string]any {
		return map[manifest.NamedResource][]map[string]any{parent: {m}}
	}
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	secret := func(tlsCrt string) map[string]any {
		return map[string]any{
			"kind":     "Secret",
			"metadata": map[string]any{"name": "webhook", "namespace": "kube-system"},
			"data":     map[string]any{"tls.crt": b64(tlsCrt), "tls.key": b64("-----BEGIN PRIVATE KEY-----\n" + tlsCrt + "\n-----END PRIVATE KEY-----")},
		}
	}
	crd := func(caCert string) map[string]any {
		return map[string]any{
			"kind":     "CustomResourceDefinition",
			"metadata": map[string]any{"name": "things.example.com"},
			"spec": map[string]any{"conversion": map[string]any{"webhook": map[string]any{
				"clientConfig": map[string]any{"caBundle": b64(caCert)},
			}}},
		}
	}

	// Two renders mint different certs (genSignedCert); nothing the PR did.
	certA := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----"
	certB := "-----BEGIN CERTIFICATE-----\nBBBB\n-----END CERTIFICATE-----"

	if got := pairChanges(mk(secret(certA)), mk(secret(certB))); len(got) != 0 {
		t.Errorf("rotating Secret cert should be suppressed, got %d: %+v", len(got), got)
	}
	if got := pairChanges(mk(crd(certA)), mk(crd(certB))); len(got) != 0 {
		t.Errorf("rotating CRD caBundle should be suppressed, got %d: %+v", len(got), got)
	}

	// A genuine key set change still surfaces despite the cert rotating too.
	withExtra := secret(certB)
	withExtra["data"].(map[string]any)["new.key"] = b64("value")
	got := pairChanges(mk(secret(certA)), mk(withExtra))
	if len(got) != 1 || got[0].Status != "changed" {
		t.Fatalf("added Secret key should surface as one changed resource, got %+v", got)
	}
}

func TestPairChanges_StripsVolatileChurn(t *testing.T) {
	t.Parallel()
	parent := manifest.NamedResource{Kind: "HelmRelease", Namespace: "apps", Name: "vol"}
	// A volsync ReplicationSource carrying both kinds of formerly-volatile
	// value: checksum/* annotations (incl. the plural checksum/secrets the old
	// exact-match list missed) and the spec.restic.unlock render timestamp.
	src := func(checksum, unlock string) map[manifest.NamedResource][]map[string]any {
		m := res("ReplicationSource", "apps", "data", map[string]any{
			"spec": map[string]any{"restic": map[string]any{"repository": "backups", "unlock": unlock}},
		})
		m["metadata"].(map[string]any)["annotations"] = map[string]any{
			"checksum/config":  checksum,
			"checksum/secrets": checksum,
		}
		return map[manifest.NamedResource][]map[string]any{parent: {m}}
	}

	// Rotating checksum/* annotations stay duplicate noise (the hashed content
	// change shows directly) — stripAttrs still deletes them, so
	// they alone must not surface a change.
	if got := pairChanges(src("aaaa", "20240101000000"), src("bbbb", "20240101000000")); len(got) != 0 {
		t.Errorf("rotating checksum/* should be stripped, got %d change(s): %+v", len(got), got)
	}

	// Since flate 0.3.4, spec.restic.unlock is NOT stripped: the deterministic
	// render clock pins `{{ now }}`, so both sides of a
	// RenderTrees render the identical timestamp and a difference here is a
	// genuine change (e.g. the chart altered its date format) that must surface.
	if got := pairChanges(src("aaaa", "20240101000000"), src("aaaa", "20240102000000")); len(got) != 1 {
		t.Errorf("a differing spec.restic.unlock is a genuine change under the deterministic clock, got %d change(s): %+v", len(got), got)
	}
}

func deploy(ns, name, image string) map[string]any {
	return res("Deployment", ns, name, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "c", "image": image}},
		}}},
	})
}

// TestCollectImages covers the reference detection: a value under an image
// field counts with or without a version, while any other string counts only
// when it is a full repository reference.
func TestCollectImages(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		doc  map[string]any
		want map[string][]string
	}{
		{"untagged container image", map[string]any{"image": "nginx"}, map[string][]string{"nginx": {""}}},
		// The untagged values below count only because of the field they sit
		// under: the same strings under any other field are not references.
		{
			"imageName field",
			map[string]any{"spec": map[string]any{"imageName": "ghcr.io/cloudnative-pg/postgresql"}},
			map[string][]string{"ghcr.io/cloudnative-pg/postgresql": {""}},
		},
		{
			"Image-suffixed field",
			map[string]any{"spec": map[string]any{"initImage": "busybox"}},
			map[string][]string{"busybox": {""}},
		},
		{
			"reference under an image object",
			map[string]any{"image": map[string]any{"reference": "nginx", "pullPolicy": "IfNotPresent"}},
			map[string][]string{"nginx": {""}},
		},
		{
			"reference outside an image field",
			map[string]any{"source": map[string]any{"reference": "nginx"}},
			map[string][]string{},
		},
		{
			"image field inside a list",
			map[string]any{"containers": []any{map[string]any{"image": "busybox"}}},
			map[string][]string{"busybox": {""}},
		},
		{
			"full reference in an arbitrary field",
			map[string]any{"env": []any{map[string]any{"name": "SIDECAR", "value": "ghcr.io/example/sidecar:2"}}},
			map[string][]string{"ghcr.io/example/sidecar": {"2"}},
		},
		{
			"non-references in arbitrary fields",
			map[string]any{"data": map[string]any{
				"url":      "https://example.com/path:8080",
				"path":     "/usr/local/bin:/usr/bin",
				"template": "${REGISTRY}/app:1",
				"short":    "nginx:1.25",
				"untagged": "ghcr.io/example/app",
			}},
			map[string][]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := collectImages(tc.doc)
			if !maps.EqualFunc(got, tc.want, slices.Equal[[]string]) {
				t.Errorf("collectImages() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestImageChanges(t *testing.T) {
	t.Parallel()
	changes := []diff.Change{
		{Status: "changed", Kind: "Deployment", Namespace: "apps", Name: "web",
			Old: deploy("apps", "web", "ghcr.io/app:1.0"), New: deploy("apps", "web", "ghcr.io/app:2.0")},
		{Status: "added", Kind: "Deployment", Namespace: "apps", Name: "new",
			Old: nil, New: deploy("apps", "new", "ghcr.io/tool:5")},
	}

	got := imageChanges(changes)
	if len(got) != 2 {
		t.Fatalf("got %d image changes, want 2: %+v", len(got), got)
	}
	// sorted by Name: ghcr.io/app then ghcr.io/tool
	upgrade := got[0]
	if upgrade.Name != "ghcr.io/app" || upgrade.From != "1.0" || upgrade.To != "2.0" {
		t.Errorf("upgrade = %+v, want ghcr.io/app 1.0→2.0", upgrade)
	}
	if len(upgrade.Refs) != 1 || upgrade.Refs[0] != "Deployment apps/web" {
		t.Errorf("upgrade.Refs = %v", upgrade.Refs)
	}
	added := got[1]
	if added.Name != "ghcr.io/tool" || added.From != "" || added.To != "5" {
		t.Errorf("added = %+v, want ghcr.io/tool ''→5", added)
	}
}

// deployWithInit builds a Deployment with a main container and (when init != "")
// an init container, so a single resource can reference one repo at two tags.
func deployWithInit(ns, name, main, init string) map[string]any {
	spec := map[string]any{"containers": []any{map[string]any{"name": "c", "image": main}}}
	if init != "" {
		spec["initContainers"] = []any{map[string]any{"name": "i", "image": init}}
	}
	return res("Deployment", ns, name, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": spec}},
	})
}

// TestImageChanges_SameRepoMultipleTags guards against the last-write-wins
// collapse: a repository referenced at two tags at once (a main and an init
// container) must not be flattened to one version and reported as a transition
// no container underwent. Here the PR only deletes the init container (which
// pinned the newer tag) and leaves the main container's tag untouched, so the
// one honest change is the removal of the init's tag — never a "1.26 → 1.25"
// downgrade of the main container.
func TestImageChanges_SameRepoMultipleTags(t *testing.T) {
	t.Parallel()
	changes := []diff.Change{{
		Status: "changed", Kind: "Deployment", Namespace: "apps", Name: "web",
		Old: deployWithInit("apps", "web", "ghcr.io/app:1.25", "ghcr.io/app:1.26"),
		New: deployWithInit("apps", "web", "ghcr.io/app:1.25", ""),
	}}
	got := imageChanges(changes)
	if len(got) != 1 {
		t.Fatalf("got %d image changes, want 1 (the init tag removed): %+v", len(got), got)
	}
	if c := got[0]; c.Name != "ghcr.io/app" || c.From != "1.26" || c.To != "" {
		t.Errorf("got %+v, want ghcr.io/app 1.26→'' (a removal), not a fabricated downgrade", c)
	}
}

// TestImageChanges_RenameMergesTransition: a chart restructure removes the old
// resource (pure removal of the image) and adds a differently-named one (pure
// addition). The two halves must reconcile into the single real version bump the
// cluster undergoes, not read as one image vanishing and another appearing.
func TestImageChanges_RenameMergesTransition(t *testing.T) {
	t.Parallel()
	changes := []diff.Change{
		{Status: "removed", Kind: "Deployment", Namespace: "rook", Name: "old-provisioner",
			Old: deploy("rook", "old-provisioner", "quay.io/cephcsi/cephcsi:v3.16.2"), New: nil},
		{Status: "added", Kind: "Deployment", Namespace: "rook", Name: "new-provisioner",
			Old: nil, New: deploy("rook", "new-provisioner", "quay.io/cephcsi/cephcsi:v3.17.0")},
	}
	got := imageChanges(changes)
	if len(got) != 1 {
		t.Fatalf("got %d image changes, want 1 merged transition: %+v", len(got), got)
	}
	c := got[0]
	if c.Name != "quay.io/cephcsi/cephcsi" || c.From != "v3.16.2" || c.To != "v3.17.0" {
		t.Errorf("got %+v, want cephcsi v3.16.2→v3.17.0 (the real bump)", c)
	}
	if len(c.Refs) != 2 {
		t.Errorf("merged refs should union both resources, got %v", c.Refs)
	}
}

// TestImageChanges_RelocationDropped: an image at the same version on both sides,
// split across a rename, is a pure relocation — the running image is unchanged,
// so it must not appear in the Image changes list at all.
func TestImageChanges_RelocationDropped(t *testing.T) {
	t.Parallel()
	changes := []diff.Change{
		{Status: "removed", Kind: "Deployment", Namespace: "rook", Name: "old",
			Old: deploy("rook", "old", "registry.k8s.io/sig-storage/csi-resizer:v2.1.0"), New: nil},
		{Status: "added", Kind: "Deployment", Namespace: "rook", Name: "new",
			Old: nil, New: deploy("rook", "new", "registry.k8s.io/sig-storage/csi-resizer:v2.1.0")},
	}
	if got := imageChanges(changes); len(got) != 0 {
		t.Fatalf("a same-version relocation is not an image change, got %+v", got)
	}
}

// TestImageChanges_AmbiguousNotMerged: two removals and one addition of the same
// repo are ambiguous to pair, so they stay discrete — reconciliation must not
// fabricate a transition, mirroring TestImageChanges_SameRepoMultipleTags.
func TestImageChanges_AmbiguousNotMerged(t *testing.T) {
	t.Parallel()
	changes := []diff.Change{
		{Status: "removed", Kind: "Deployment", Namespace: "a", Name: "r1",
			Old: deploy("a", "r1", "reg/x:1.0"), New: nil},
		{Status: "removed", Kind: "Deployment", Namespace: "a", Name: "r2",
			Old: deploy("a", "r2", "reg/x:1.1"), New: nil},
		{Status: "added", Kind: "Deployment", Namespace: "a", Name: "n1",
			Old: nil, New: deploy("a", "n1", "reg/x:2.0")},
	}
	got := imageChanges(changes)
	if len(got) != 3 {
		t.Fatalf("ambiguous repo must stay discrete, got %d: %+v", len(got), got)
	}
	for _, c := range got {
		if c.From != "" && c.To != "" {
			t.Errorf("no merged transition expected for an ambiguous repo, got %+v", c)
		}
	}
}

// TestImageChanges_MergedMoveFoldsIntoRealBump: one resource bumps an image in
// place (A→B) while a rename relocates the same image at the same versions on
// another (a pure removal at A + a pure addition at B). The reconciled move
// (A→B) coincides with the real bump, so it must fold into that single entry
// (unioning refs) — not append a duplicate that lists the image, and flags its
// major bump, twice.
func TestImageChanges_MergedMoveFoldsIntoRealBump(t *testing.T) {
	t.Parallel()
	changes := []diff.Change{
		{Status: "changed", Kind: "Deployment", Namespace: "apps", Name: "web",
			Old: deploy("apps", "web", "reg/app:1.0.0"), New: deploy("apps", "web", "reg/app:2.0.0")},
		{Status: "removed", Kind: "Deployment", Namespace: "apps", Name: "old",
			Old: deploy("apps", "old", "reg/app:1.0.0"), New: nil},
		{Status: "added", Kind: "Deployment", Namespace: "apps", Name: "new",
			Old: nil, New: deploy("apps", "new", "reg/app:2.0.0")},
	}
	got := imageChanges(changes)
	if len(got) != 1 {
		t.Fatalf("a merged move coinciding with a real bump must fold into one entry, got %d: %+v", len(got), got)
	}
	c := got[0]
	if c.Name != "reg/app" || c.From != "1.0.0" || c.To != "2.0.0" {
		t.Errorf("got %+v, want reg/app 1.0.0→2.0.0", c)
	}
	if len(c.Refs) != 3 {
		t.Errorf("folded entry should union all three referencing resources, got %v", c.Refs)
	}
}

// TestImageChanges_DigestPinnedKeepsTag: a Renovate-style pin ("tag@sha256:…")
// must keep the tag in the version — flate's image.Split would reduce both sides
// to opaque digests, hiding the human-readable bump and starving the semver
// major-bump check.
func TestImageChanges_DigestPinnedKeepsTag(t *testing.T) {
	t.Parallel()
	const (
		oldRef = "ghcr.io/home-operations/sonarr:4.0.19.3009@sha256:67815effd2ea18398ffc2011d974b8b1cd3939eec5aa74688ffbf371ff65dd84"
		newRef = "ghcr.io/home-operations/sonarr:4.0.19.3011@sha256:47d56de90c81eb2a8f0d36771328a95e7299609579b88db82b1473c314f26a47"
	)
	changes := []diff.Change{{Status: "changed", Kind: "Deployment", Namespace: "default", Name: "sonarr",
		Old: deploy("default", "sonarr", oldRef), New: deploy("default", "sonarr", newRef)}}
	got := imageChanges(changes)
	if len(got) != 1 {
		t.Fatalf("got %d image changes, want 1: %+v", len(got), got)
	}
	c := got[0]
	if c.Name != "ghcr.io/home-operations/sonarr" ||
		c.From != "4.0.19.3009@sha256:67815effd2ea18398ffc2011d974b8b1cd3939eec5aa74688ffbf371ff65dd84" ||
		c.To != "4.0.19.3011@sha256:47d56de90c81eb2a8f0d36771328a95e7299609579b88db82b1473c314f26a47" {
		t.Errorf("got %+v, want the tag kept ahead of the digest on both sides", c)
	}
}

func TestSplitRef(t *testing.T) {
	t.Parallel()
	const digest = "sha256:67815effd2ea18398ffc2011d974b8b1cd3939eec5aa74688ffbf371ff65dd84"
	cases := []struct{ ref, name, version string }{
		{"ghcr.io/app:1.2.3", "ghcr.io/app", "1.2.3"},
		{"ghcr.io/app@" + digest, "ghcr.io/app", digest},
		{"ghcr.io/app:1.2.3@" + digest, "ghcr.io/app", "1.2.3@" + digest},
		{"localhost:5000/app:v2", "localhost:5000/app", "v2"}, // a registry port is not the version
		{"ghcr.io/app", "ghcr.io/app", ""},
		{"not a ref", "not a ref", ""},
	}
	for _, tc := range cases {
		name, version := splitRef(tc.ref)
		if name != tc.name || version != tc.version {
			t.Errorf("splitRef(%q) = (%q, %q), want (%q, %q)", tc.ref, name, version, tc.name, tc.version)
		}
	}
}

func TestRenderFailures(t *testing.T) {
	t.Parallel()
	hr := func(ns, name string) manifest.NamedResource {
		return manifest.NamedResource{Group: manifest.HelmReleaseDomain, Kind: manifest.KindHelmRelease, Namespace: ns, Name: name}
	}
	failed := func(entries ...any) map[manifest.NamedResource]orchestrator.StatusInfo {
		out := map[manifest.NamedResource]orchestrator.StatusInfo{}
		for i := 0; i < len(entries); i += 2 {
			out[entries[i].(manifest.NamedResource)] = orchestrator.StatusInfo{Message: entries[i+1].(string)}
		}
		return out
	}
	cases := []struct {
		name       string
		base, head map[manifest.NamedResource]orchestrator.StatusInfo
		want       []api.RenderFailure
	}{
		{"nothing failed", nil, failed(), nil},
		{
			"base only is labelled base",
			failed(hr("a", "x"), "base failed"), nil,
			[]api.RenderFailure{{Parent: "HelmRelease a/x", Message: "base failed", Side: api.SideBase}},
		},
		{
			"head only is labelled head",
			nil, failed(hr("a", "x"), "head failed"),
			[]api.RenderFailure{{Parent: "HelmRelease a/x", Message: "head failed", Side: api.SideHead}},
		},
		{
			// The head message is the post-merge truth.
			"both sides dedup to one entry with the head message",
			failed(hr("a", "x"), "base failed"), failed(hr("a", "x"), "also failed on head"),
			[]api.RenderFailure{{Parent: "HelmRelease a/x", Message: "also failed on head", Side: api.SideBoth}},
		},
		{
			// Same label, different group: one entry per label.
			"dedup by label",
			failed(hr("a", "x"), "base failed"),
			failed(manifest.NamedResource{Kind: manifest.KindHelmRelease, Namespace: "a", Name: "x"}, "head failed"),
			[]api.RenderFailure{{Parent: "HelmRelease a/x", Message: "head failed", Side: api.SideBoth}},
		},
		{
			"sorted by parent",
			failed(hr("b", "y"), "base failed"), failed(hr("a", "x"), "head failed"),
			[]api.RenderFailure{
				{Parent: "HelmRelease a/x", Message: "head failed", Side: api.SideHead},
				{Parent: "HelmRelease b/y", Message: "base failed", Side: api.SideBase},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := renderFailures(tc.base, tc.head); !slices.Equal(got, tc.want) {
				t.Errorf("renderFailures = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestCollectSide_ProducerTree covers the producer tree collectSide records
// for the withholding and removal walks: only Runnable documents get an edge,
// to the batch that emitted them, and a nil parent is the zero id.
func TestCollectSide_ProducerTree(t *testing.T) {
	t.Parallel()
	ksDoc := func(name string) map[string]any {
		return map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
			"metadata": map[string]any{"name": name, "namespace": "flux-system"},
		}
	}
	hrDoc := map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "demo", "namespace": "default"},
	}
	parse := func(doc map[string]any) manifest.BaseManifest {
		t.Helper()
		doc = manifest.DeepCopyMap(doc)
		doc["spec"] = map[string]any{"interval": "1h", "path": "./apps", "sourceRef": map[string]any{"kind": "GitRepository", "name": "flux-system"}}
		parsed, err := manifest.ParseDoc(doc, manifest.ParseDocOptions{})
		if err != nil {
			t.Fatalf("ParseDoc: %v", err)
		}
		return parsed.Object
	}
	apps := parse(ksDoc("apps"))
	renderErr := errors.New("current snapshot: schedule: boom")
	runs := []orchestrator.Rendered{
		{ID: manifest.TreeID{Cluster: ".", Side: manifest.TreeBase}, Complete: true, Result: &orchestrator.Result{}},
		{ID: manifest.TreeID{Cluster: ".", Side: manifest.TreeHead}, Complete: true, Err: renderErr, Result: &orchestrator.Result{
			Manifests: []manifest.DocumentBatch{
				{Parent: nil, Documents: []map[string]any{ksDoc("apps")}},
				{Parent: apps, Documents: []map[string]any{hrDoc, res("ConfigMap", "default", "demo", nil)}},
			},
		}},
	}
	got := collectSide(runs, manifest.TreeHead)

	appsID := manifest.NamedResource{Group: manifest.FluxKustomizeDomain, Kind: manifest.KindKustomization, Namespace: "flux-system", Name: "apps"}
	demoID := manifest.NamedResource{Group: manifest.HelmReleaseDomain, Kind: manifest.KindHelmRelease, Namespace: "default", Name: "demo"}
	want := map[manifest.NamedResource]manifest.NamedResource{
		appsID: {},     // a nil parent maps to the zero id
		demoID: appsID, // a Runnable doc maps to its batch parent
	}
	if !maps.Equal(got.producer, want) {
		t.Errorf("producer = %v, want %v (the ConfigMap is not Runnable)", got.producer, want)
	}
	if !errors.Is(got.err, renderErr) {
		t.Errorf("err = %v, want the side's Rendered.Err", got.err)
	}
	if base := collectSide(runs, manifest.TreeBase); base.err != nil || len(base.producer) != 0 {
		t.Errorf("clean empty base side = %+v, want no err and no producer edges", base)
	}
}
