package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/home-operations/konflate/internal/api"
	"github.com/home-operations/konflate/internal/config"
)

func sampleSummaryEnv() api.DiffEnvelope {
	return api.DiffEnvelope{
		Status: api.JobReady,
		PR:     api.PR{Number: 142},
		Diff: &api.DiffResult{
			HeadSHA:  "1a2b3c4d5e6f78901234567890abcdef12345678",
			Summary:  api.DiffSummary{Added: 2, Changed: 3, Removed: 1},
			Impact:   api.Impact{Resources: 6, Parents: 2, CRDs: 1},
			Warnings: []api.Warning{{Level: api.LevelCaution, Rule: "replicas-zero", Resource: "Deployment web/api", Detail: "replicas set to 0"}},
			Failures: []api.RenderFailure{{Parent: "HelmRelease media/plex", Message: "values don't meet the schema"}},
			Images:   []api.ImageChange{{Name: "ghcr.io/rook/ceph", From: "v1.14.9", To: "v1.15.0"}},
		},
	}
}

func TestSummaryMarkdown_BlockingTierSeparateFromCaution(t *testing.T) {
	t.Parallel()
	env := api.DiffEnvelope{
		Status: api.JobReady,
		PR:     api.PR{Number: 7},
		Diff: &api.DiffResult{
			HeadSHA: "abc1234",
			Summary: api.DiffSummary{Changed: 1},
			Impact:  api.Impact{Resources: 1},
			Warnings: []api.Warning{
				{Level: api.LevelBlocking, Rule: "image-not-found", Resource: "Deployment web/api", Detail: "image ghcr.io/x:9.9.9 not found upstream"},
				{Level: api.LevelCaution, Rule: "replicas-zero", Resource: "Deployment web/api", Detail: "replicas set to 0"},
			},
		},
	}
	// Blocking → red [!CAUTION]; caution → amber [!WARNING], its own block. The
	// alert box supplies the titled icon, so the items follow the marker directly
	// with no repeated "Blocker"/"Caution" headline.
	md := summaryMarkdown(env, "", true, "", "")
	for _, want := range []string{
		"> [!CAUTION]\n> - `Deployment web/api`: image ghcr.io/x:9.9.9 not found upstream",
		"> [!WARNING]\n> - `Deployment web/api`: replicas set to 0",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("blocking markdown missing %q\n---\n%s", want, md)
		}
	}
	if strings.Contains(md, "Blocker") || strings.Contains(md, "⚠") {
		t.Errorf("github flavour must not repeat the box's title inside it:\n%s", md)
	}
	// A render failure joins the blocker in the same red box (both fail the
	// check) — blockers first — rather than opening a second [!CAUTION].
	env.Diff.Failures = []api.RenderFailure{{Parent: "HelmRelease media/plex", Message: "values don't meet the schema"}}
	merged := summaryMarkdown(env, "", true, "", "")
	if n := strings.Count(merged, "[!CAUTION]"); n != 1 {
		t.Errorf("blocker + render failure should share one [!CAUTION] box, got %d:\n%s", n, merged)
	}
	if bi, fi := strings.Index(merged, "not found upstream"), strings.Index(merged, "values don't meet"); bi < 0 || fi < 0 || bi > fi {
		t.Errorf("blocker should precede the render failure in the shared box:\n%s", merged)
	}
	if strings.Contains(merged, "render failure") {
		t.Errorf("no headline in the shared box:\n%s", merged)
	}
	// Blocking (higher severity) renders before the caution block.
	if bi, ci := strings.Index(md, "[!CAUTION]"), strings.Index(md, "[!WARNING]"); bi < 0 || ci < 0 || bi > ci {
		t.Errorf("blocking block should render before caution (blocking=%d caution=%d)\n%s", bi, ci, md)
	}
	// The plain flavour has no box, so it keeps the glyph + title — singular with
	// one finding each (the blocker must not be double-counted into the cautions).
	plain := summaryMarkdown(env, "", false, "", "")
	for _, want := range []string{"**⛔ Blocker**", "**⚠ Caution**"} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain markdown missing %q\n---\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "Cautions") {
		t.Errorf("blocking warning leaked into the caution count:\n%s", plain)
	}
}

func TestSummaryMarkdown_GitHubAdmonitions(t *testing.T) {
	t.Parallel()
	md := summaryMarkdown(sampleSummaryEnv(), "https://k.example/#/pr/142", true, "", "")
	for _, want := range []string{
		"<!-- konflate:pr-142 -->",
		"> [!NOTE]",
		"**+2 added · 3 changed · −1 removed**: 6 resources across 2 apps · 1 CRD",
		// Alert colours match the list pills: caution = amber [!WARNING], failure = red [!CAUTION].
		"> [!WARNING]\n> - `Deployment web/api`: replicas set to 0",
		"> [!CAUTION]\n> - `HelmRelease media/plex`: values don't meet the schema",
		"| image | from | to | upstream |\n|---|---|---|---|\n",
		// Nothing verified on the fixture → the column says so rather than staying silent.
		"| `ghcr.io/rook/ceph` | `v1.14.9` | `v1.15.0` | ❔ |",
		// Provenance and the review link share one small footer line.
		"<sub>konflate · rendered `1a2b3c4` · [full diff →](https://k.example/#/pr/142)</sub>",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("github markdown missing %q\n---\n%s", want, md)
		}
	}
	// Severity order: the red box, the amber box, then the neutral headline note,
	// and only then the informational images.
	order := []string{"[!CAUTION]", "[!WARNING]", "[!NOTE]", "| image | from | to |"}
	last := -1
	for _, marker := range order {
		at := strings.Index(md, marker)
		if at < last {
			t.Errorf("%s is out of order; want %v top to bottom:\n%s", marker, order, md)
		}
		last = at
	}
}

func TestMdDetail_FieldPathsAsCode(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"values don't meet the schema: .image.tag is required", "values don't meet the schema: `.image.tag` is required"},
		{"spec.suspend set; reconciliation freezes on merge", "`spec.suspend` set; reconciliation freezes on merge"},
		{"still declared in spec.dependsOn by Kustomization a/b; those will wedge", "still declared in `spec.dependsOn` by Kustomization a/b; those will wedge"},
		// Several paths, comma-separated, and a sentence-ending full stop stays outside.
		{"spec.selector, spec.template changed; immutable on Deployment.", "`spec.selector`, `spec.template` changed; immutable on Deployment."},
		{"(spec.template.spec.containers[0].image)", "(`spec.template.spec.containers[0].image`)"},
		// Not field paths: versions, image refs, hostnames.
		{"major version bump 88.6.1 → 89.0.0 of the OCI source", "major version bump 88.6.1 → 89.0.0 of the OCI source"},
		{"image ghcr.io/x:1.2 not found in upstream registry", "image ghcr.io/x:1.2 not found in upstream registry"},
		// Forge text stays defanged on both sides of a path.
		{"[x](u) .spec.a `b`", "\\[x\\](u) `.spec.a` \\`b\\`"},
	}
	for _, c := range cases {
		if got := mdDetail(c.in); got != c.want {
			t.Errorf("mdDetail(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// .Sections.Failing gives a custom template the same single red box the
// default body uses; on the plain flavour it is the two labelled blocks.
func TestSummarySections_Failing(t *testing.T) {
	t.Parallel()
	d := &api.DiffResult{
		Warnings: []api.Warning{{Level: api.LevelBlocking, Rule: "image-not-found", Resource: "Deployment web/api", Detail: "image x:1 not found in upstream registry"}},
		Failures: []api.RenderFailure{{Parent: "HelmRelease media/plex", Message: "values don't meet the schema"}},
	}
	gh := summarySectionsFor(d, true)
	if strings.Count(gh.Failing, "[!CAUTION]") != 1 || !strings.Contains(gh.Failing, "x:1 not found") || !strings.Contains(gh.Failing, "values don't meet") {
		t.Errorf("github .Sections.Failing should be one box with both items:\n%s", gh.Failing)
	}
	// The per-block sections are headline-less on GitHub too, like the merged one.
	if strings.Contains(gh.Failures, "render failure") {
		t.Errorf("github .Sections.Failures should carry no headline:\n%s", gh.Failures)
	}
	plain := summarySectionsFor(d, false)
	for _, want := range []string{"**⛔ Blocker**", "**⛔ Render failure**"} {
		if !strings.Contains(plain.Failing, want) {
			t.Errorf("plain .Sections.Failing missing %q:\n%s", want, plain.Failing)
		}
	}
}

// A render failure names its side when it is not only the head's; all stay in
// the one red block.
func TestFailureItems_Side(t *testing.T) {
	t.Parallel()
	cases := []struct {
		side api.FailureSide
		want string
	}{
		{api.SideHead, "values schema"},
		{"", "values schema"}, // no side recorded
		{api.SideBase, "values schema (base only)"},
		{api.SideBoth, "values schema (also fails on the base branch)"},
	}
	for _, tc := range cases {
		t.Run("side "+string(tc.side), func(t *testing.T) {
			t.Parallel()
			d := &api.DiffResult{Failures: []api.RenderFailure{{Parent: "HelmRelease media/plex", Message: "values schema", Side: tc.side}}}
			if got := failureItems(d); len(got) != 1 || got[0].code != "HelmRelease media/plex" || got[0].detail != tc.want {
				t.Errorf("failureItems = %+v, want detail %q", got, tc.want)
			}
			if gh := summarySectionsFor(d, true).Failing; strings.Count(gh, "[!CAUTION]") != 1 {
				t.Errorf("the failure belongs in the one red box:\n%s", gh)
			}
		})
	}
}

func TestSummaryMarkdown_FooterVersion(t *testing.T) {
	t.Parallel()
	env := sampleSummaryEnv()
	if md := summaryMarkdown(env, "", true, "v9.9.9", ""); !strings.Contains(md, "<sub>konflate v9.9.9 · rendered `1a2b3c4`</sub>") {
		t.Errorf("footer should carry the build version:\n%s", md)
	}
	// Unset (a local build before main stamps it) → just "konflate", no dangling space.
	if md := summaryMarkdown(env, "", true, "", ""); !strings.Contains(md, "<sub>konflate · rendered `1a2b3c4`</sub>") {
		t.Errorf("footer without a version:\n%s", md)
	}
}

func TestImpactPhrase(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		d    api.DiffResult
		want string
	}{
		{"single term names the resources directly",
			api.DiffResult{Summary: api.DiffSummary{Changed: 6}, Impact: api.Impact{Resources: 6, Parents: 6}},
			"**6 resources changed** across 6 apps"},
		{"single term, singular",
			api.DiffResult{Summary: api.DiffSummary{Added: 1}, Impact: api.Impact{Resources: 1, Parents: 1}},
			"**1 resource added** across 1 app"},
		{"zero terms dropped, total kept for a mixed delta",
			api.DiffResult{Summary: api.DiffSummary{Added: 1, Changed: 1}, Impact: api.Impact{Resources: 2, Parents: 1, CRDs: 1}},
			"**+1 added · 1 changed**: 2 resources across 1 app · 1 CRD"},
		{"no parents",
			api.DiffResult{Summary: api.DiffSummary{Removed: 3}, Impact: api.Impact{Resources: 3}},
			"**3 resources removed**"},
		{"nothing changed (failures only)",
			api.DiffResult{},
			"no rendered changes"},
		{"truncated",
			api.DiffResult{Summary: api.DiffSummary{Changed: 400}, Impact: api.Impact{Resources: 400, Parents: 9}, Truncated: 100},
			"**400 resources changed** across 9 apps · 100 not shown"},
		{"withheld rides with the count",
			api.DiffResult{Summary: api.DiffSummary{Changed: 1}, Impact: api.Impact{Resources: 1, Parents: 1}, Withheld: 3},
			"**1 resource changed** across 1 app · 3 withheld"},
		{"withheld with nothing else rendered",
			api.DiffResult{Withheld: 179},
			"no rendered changes · 179 withheld"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := impactPhrase(&tc.d); got != tc.want {
				t.Errorf("impactPhrase = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSummaryMarkdown_PlainHasNoAdmonitions(t *testing.T) {
	t.Parallel()
	md := summaryMarkdown(sampleSummaryEnv(), "", false, "", "")
	if strings.Contains(md, "[!NOTE]") || strings.Contains(md, "[!CAUTION]") || strings.Contains(md, "[!WARNING]") {
		t.Errorf("plain markdown must not use GitHub admonitions:\n%s", md)
	}
	for _, want := range []string{"**⚠ Caution**", "**⛔ Render failure**"} {
		if !strings.Contains(md, want) {
			t.Errorf("plain markdown missing %q\n---\n%s", want, md)
		}
	}
	// No review URL → no link in the footer.
	if strings.Contains(md, "full diff →") {
		t.Errorf("empty review URL should omit the link:\n%s", md)
	}
}

func TestSummaryMarkdown_Routine(t *testing.T) {
	t.Parallel()
	env := api.DiffEnvelope{
		Status: api.JobReady,
		PR:     api.PR{Number: 7},
		Diff: &api.DiffResult{
			HeadSHA: "abcdef1234567890",
			Summary: api.DiffSummary{Changed: 2},
			Impact:  api.Impact{Resources: 2, Parents: 1},
			Images:  []api.ImageChange{{Name: "ghcr.io/x", From: "1.0", To: "1.1"}},
			Routine: true,
		},
	}
	// GitHub flavour: a green [!TIP] naming itself and carrying the headline
	// counts — so the separate [!NOTE] impact line is dropped — and, being
	// routine, no caution/failure blocks.
	md := summaryMarkdown(env, "", true, "", "")
	for _, want := range []string{"> [!TIP]", "**Routine**: only container-image and chart-version changes; 2 resources across 1 app"} {
		if !strings.Contains(md, want) {
			t.Errorf("routine PR github markdown missing %q\n---\n%s", want, md)
		}
	}
	if strings.Contains(md, "[!NOTE]") || strings.Contains(md, "[!CAUTION]") || strings.Contains(md, "[!WARNING]") {
		t.Errorf("a routine PR carries only the tip — no impact note, caution, or failure blocks:\n%s", md)
	}
	// The tip carries the whole scope, including the truncation cue and CRD
	// count, since the impact line is dropped for a routine PR.
	env.Diff.Impact.CRDs = 3
	env.Diff.Truncated = 40
	if md := summaryMarkdown(env, "", true, "", ""); !strings.Contains(md, "2 resources across 1 app · 3 CRDs · 40 not shown") {
		t.Errorf("routine tip must keep the CRD count and the truncation cue:\n%s", md)
	}
	env.Diff.Impact.CRDs, env.Diff.Truncated = 0, 0
	// Plain flavour: the bold line, no admonition syntax.
	plain := summaryMarkdown(env, "", false, "", "")
	if strings.Contains(plain, "[!TIP]") {
		t.Errorf("plain markdown must not use admonitions:\n%s", plain)
	}
	if !strings.Contains(plain, "**Routine**") {
		t.Errorf("plain routine line missing:\n%s", plain)
	}
}

func TestSummaryMarkdown_EscapesForgeText(t *testing.T) {
	t.Parallel()
	env := sampleSummaryEnv()
	// What a malicious PR might craft into a render error: a pipe (table break),
	// raw HTML (injection), and a newline (would split the list item).
	env.Diff.Failures = []api.RenderFailure{{
		Parent: "HelmRelease ns/app",
		// A pipe (table break), raw HTML, a newline (would split the list item), and
		// Markdown that — unescaped — would inject a clickable link, a remote image,
		// and a code span into konflate's own comment/check-run.
		Message: "boom | <script>alert(1)</script>\nsecond line [click](https://evil.example) ![x](https://evil.example/p.png) `code`",
	}}
	md := summaryMarkdown(env, "", true, "", "")
	if strings.Contains(md, "<script>") {
		t.Errorf("raw HTML must be escaped:\n%s", md)
	}
	if !strings.Contains(md, "&lt;script&gt;") {
		t.Errorf("expected HTML-escaped tags:\n%s", md)
	}
	if !strings.Contains(md, `boom \|`) {
		t.Errorf("expected escaped table pipe:\n%s", md)
	}
	if strings.Contains(md, "\nsecond line") {
		t.Errorf("a newline in a message must collapse to a space:\n%s", md)
	}
	// The Markdown link/image syntax must be defanged: the brackets are
	// backslash-escaped, so no [text](url) link or ![alt](url) image forms.
	if strings.Contains(md, "[click](") || strings.Contains(md, "![x](") {
		t.Errorf("forge text must not inject a Markdown link or image:\n%s", md)
	}
	if !strings.Contains(md, `\[click\]`) || !strings.Contains(md, `\!\[x\]`) {
		t.Errorf("expected escaped link/image brackets:\n%s", md)
	}
	// A backtick must be escaped so it can't open a code span mid-message.
	if !strings.Contains(md, "\\`code\\`") {
		t.Errorf("expected escaped code-span backticks:\n%s", md)
	}
}

func TestMdInline_DefangsMarkdown(t *testing.T) {
	t.Parallel()
	// Backslash-escaped punctuation renders as the literal character in GFM, so a
	// link/image/code/emphasis attempt is inert while the text reads unchanged.
	got := mdInline("a [l](u) ![i](u) `c` *b* _e_ ~s~ | <x>")
	want := "a \\[l\\](u) \\!\\[i\\](u) \\`c\\` \\*b\\* \\_e\\_ \\~s\\~ \\| &lt;x&gt;"
	if got != want {
		t.Errorf("mdInline mismatch:\n got %q\nwant %q", got, want)
	}
	// Parens must pass through untouched: \(...\) is Forgejo's inline-math
	// delimiter, so escaping them turns prose into KaTeX there (#349).
	if got := mdInline("recreated (or Flux force is enabled)"); got != "recreated (or Flux force is enabled)" {
		t.Errorf("parens must not be escaped, got %q", got)
	}
	// A lone backslash is escaped first, so it can't consume a following escape.
	if got := mdInline(`\`); got != `\\` {
		t.Errorf("a backslash must be escaped, got %q", got)
	}
}

func TestSummaryMarkdown_NotReady(t *testing.T) {
	t.Parallel()
	md := summaryMarkdown(api.DiffEnvelope{Status: api.JobRunning, PR: api.PR{Number: 9}}, "https://k/#/pr/9", true, "", "")
	if !strings.Contains(md, "Still rendering") {
		t.Errorf("a running PR should say it's still rendering:\n%s", md)
	}
	if strings.Contains(md, "[!CAUTION]") {
		t.Errorf("no diff yet → no caution block:\n%s", md)
	}
}

func TestSummaryMarkdown_NoChanges(t *testing.T) {
	t.Parallel()
	env := api.DiffEnvelope{
		Status: api.JobReady,
		PR:     api.PR{Number: 5},
		Diff:   &api.DiffResult{HeadSHA: "deadbeefcafef00d"},
	}
	for _, admonitions := range []bool{true, false} {
		md := summaryMarkdown(env, "", admonitions, "", "")
		if !strings.Contains(md, "No rendered changes") {
			t.Errorf("admonitions=%v: expected a no-changes message:\n%s", admonitions, md)
		}
		if strings.Contains(md, "added ·") {
			t.Errorf("admonitions=%v: no-op summary must omit the impact line:\n%s", admonitions, md)
		}
		if !strings.Contains(md, "rendered `deadbee`") {
			t.Errorf("admonitions=%v: no-op summary should still carry provenance:\n%s", admonitions, md)
		}
	}
}

func TestSummaryMarkdown_RefreshError(t *testing.T) {
	t.Parallel()
	env := sampleSummaryEnv()
	env.RefreshError = "forge timeout"
	md := summaryMarkdown(env, "", true, "", "")
	if !strings.Contains(md, "showing the last good render") {
		t.Errorf("a refresh failure should be flagged:\n%s", md)
	}
	// The last-good diff is still rendered alongside the stale note.
	if !strings.Contains(md, "Deployment web/api") {
		t.Errorf("last-good diff content should still render:\n%s", md)
	}
}

func TestShortVer(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"", "∅"},
		{"v1.15.0", "v1.15.0"},
		{"sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("a", 6) + "…"},
		// A digest-pinned tag keeps the tag and shortens the digest half.
		{"4.0.19.3011@sha256:" + strings.Repeat("a", 64), "4.0.19.3011@sha256:aaaaaa…"},
	}
	for _, c := range cases {
		if got := shortVer(c.in); got != c.want {
			t.Errorf("shortVer(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestReviewURLFromRequest_RejectsInjection: the request-controlled host/scheme
// are embedded straight into a Markdown link, so a value carrying link-breakout
// characters must be rejected (fall back to the request Host, or drop the link),
// and a forged scheme clamped to https.
func TestReviewURLFromRequest_RejectsInjection(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: &config.Config{BasePath: ""}}

	// A well-formed forwarded host + proto → the normal review URL.
	r := httptest.NewRequest(http.MethodGet, "/api/prs/7/summary", nil)
	r.Header.Set("X-Forwarded-Host", "konflate.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := s.reviewURLFromRequest(r, 7); got != "https://konflate.example/#/pr/7" {
		t.Errorf("valid host/proto: got %q", got)
	}
	// An X-Forwarded-Host carrying Markdown link-breakout characters is ignored in
	// favour of the (clean) request Host, so no second link is injected.
	r2 := httptest.NewRequest(http.MethodGet, "/api/prs/7/summary", nil)
	r2.Host = "konflate.example"
	r2.Header.Set("X-Forwarded-Proto", "https")
	r2.Header.Set("X-Forwarded-Host", "evil.example) [inject](https://attacker.example")
	if got := s.reviewURLFromRequest(r2, 7); got != "https://konflate.example/#/pr/7" {
		t.Errorf("injected X-Forwarded-Host must fall back to the request Host, got %q", got)
	}
	// A forged X-Forwarded-Proto is clamped to https.
	r3 := httptest.NewRequest(http.MethodGet, "/api/prs/7/summary", nil)
	r3.Host = "konflate.example"
	r3.Header.Set("X-Forwarded-Proto", "javascript:alert(1)//")
	if got := s.reviewURLFromRequest(r3, 7); got != "https://konflate.example/#/pr/7" {
		t.Errorf("forged scheme must clamp to https, got %q", got)
	}
	// No usable host at all → no link (rather than a malformed one).
	r4 := httptest.NewRequest(http.MethodGet, "/api/prs/7/summary", nil)
	r4.Host = "bad host) with (spaces"
	if got := s.reviewURLFromRequest(r4, 7); got != "" {
		t.Errorf("an unusable host must yield no link, got %q", got)
	}
}

func TestReviewURLFromRequest_BasePath(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: &config.Config{BasePath: "/platform/konflate"}}
	r := httptest.NewRequest(http.MethodGet, "/platform/konflate/api/prs/7/summary", nil)
	r.Host = "my-domain.tld"
	r.Header.Set("X-Forwarded-Proto", "https")
	want := "https://my-domain.tld/platform/konflate/#/pr/7"
	if got := s.reviewURLFromRequest(r, 7); got != want {
		t.Errorf("base path: got %q, want %q", got, want)
	}
}

func TestReviewURL_AppendsBasePath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		public   string
		basePath string
		want     string
	}{
		{"empty public URL returns empty", "", "/platform/konflate", ""},
		{"root base path unchanged", "https://konflate.example", "", "https://konflate.example/#/pr/7"},
		{"appends basePath", "https://konflate.example", "/platform/konflate", "https://konflate.example/platform/konflate/#/pr/7"},
		{"does not double-append", "https://konflate.example/platform/konflate", "/platform/konflate", "https://konflate.example/platform/konflate/#/pr/7"},
		{"trailing slash normalized", "https://konflate.example/", "/platform/konflate", "https://konflate.example/platform/konflate/#/pr/7"},
		{"host suffix is not a path match", "https://konflate", "/konflate", "https://konflate/konflate/#/pr/7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{cfg: &config.Config{PublicURL: tt.public, BasePath: tt.basePath}}
			if got := s.reviewURL(7); got != tt.want {
				t.Errorf("reviewURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSummaryMarkdown_ImageUpstreamColumn(t *testing.T) {
	t.Parallel()
	env := api.DiffEnvelope{
		Status: api.JobReady,
		PR:     api.PR{Number: 7},
		Diff: &api.DiffResult{
			Images: []api.ImageChange{
				{Name: "ghcr.io/ok", From: "1.0", To: "1.1", Upstream: api.ImageFound},
				{Name: "ghcr.io/typo", From: "1.0", To: "1.1-typo", Upstream: api.ImageMissing},
				{Name: "ghcr.io/private", From: "1.0", To: "1.1"},
				{Name: "ghcr.io/gone", From: "1.0", To: ""},
			},
		},
	}
	md := summaryMarkdown(env, "", true, "", "")
	for _, want := range []string{
		"| image | from | to | upstream |",
		"| `ghcr.io/ok` | `1.0` | `1.1` | ✅ |",
		"| `ghcr.io/typo` | `1.0` | `1.1-typo` | ❌ |",
		"| `ghcr.io/private` | `1.0` | `1.1` | ❔ |",
		"| `ghcr.io/gone` | `1.0` | `∅` | ➖ |", // a removal has nothing to verify
	} {
		if !strings.Contains(md, want) {
			t.Errorf("image table missing %q\n---\n%s", want, md)
		}
	}
}

// TestKonflateMarker_Untagged reproduces the exact marker every prior konflate
// release wrote for a single-instance setup, so upgrading with no CommentTag/
// StatusCheckName set changes nothing for an already-open PR's existing comment.
func TestKonflateMarker_Untagged(t *testing.T) {
	t.Parallel()
	if got, want := konflateMarker(142, ""), "<!-- konflate:pr-142 -->"; got != want {
		t.Errorf("konflateMarker(142, \"\") = %q, want %q", got, want)
	}
}

// TestKonflateMarker_TagDisambiguatesInstances is the actual bug this exists to
// fix: two konflate deployments sharing one bot identity (dev/app and
// production/app both authenticating as the same GitHub App, say) render the
// same PR in a folder-per-cluster monorepo. Before CommentMarkerTag, both wrote
// the identical <!-- konflate:pr-N --> marker, so the second one to post found
// and overwrote the first's comment instead of creating its own. Distinct tags
// must produce markers where neither is a substring of the other — Contains is
// exactly the match UpsertComment runs against an existing comment body.
func TestKonflateMarker_TagDisambiguatesInstances(t *testing.T) {
	t.Parallel()
	devApp := konflateMarker(142, "dev-app")
	prodApp := konflateMarker(142, "production-app")
	if devApp == prodApp {
		t.Fatalf("dev-app and production-app produced the same marker: %q", devApp)
	}
	if strings.Contains(devApp, prodApp) || strings.Contains(prodApp, devApp) {
		t.Errorf("markers must not be substrings of each other (that's how UpsertComment matches): %q vs %q", devApp, prodApp)
	}
}

// TestKonflateMarker_VisuallySimilarTagsDoNotCollide is the exact scenario a
// lossy sanitizer (collapsing any disallowed run to one dash) would get wrong:
// "dev/app", "dev app", and "dev-app" all look like distinct operator-chosen
// tags but would sanitize down to the identical "dev-app" — silently
// reintroducing the cross-instance collision this feature exists to prevent.
// Hashing the raw tag instead sidesteps that: distinct inputs must produce
// distinct markers regardless of how visually similar they are once sanitized.
func TestKonflateMarker_VisuallySimilarTagsDoNotCollide(t *testing.T) {
	t.Parallel()
	tags := []string{"dev/app", "dev app", "dev-app"}
	seen := make(map[string]string, len(tags))
	for _, tag := range tags {
		m := konflateMarker(142, tag)
		if prior, ok := seen[m]; ok {
			t.Errorf("tags %q and %q collided on the same marker %q", prior, tag, m)
		}
		seen[m] = tag
	}
}

// TestKonflateMarker_TagIsDeterministic guards the other half of the hash
// approach: the same tag must always produce the same marker (it's how
// write-back finds its own comment to edit on a later render), and the hash
// must actually vary with the input rather than e.g. always truncating to a
// fixed string.
func TestKonflateMarker_TagIsDeterministic(t *testing.T) {
	t.Parallel()
	if a, b := konflateMarker(142, "dev-app"), konflateMarker(142, "dev-app"); a != b {
		t.Errorf("konflateMarker is not deterministic for the same tag: %q vs %q", a, b)
	}
	if a, b := konflateMarker(142, "dev-app"), konflateMarker(7, "dev-app"); a == b {
		t.Errorf("markers for different PR numbers must differ even with the same tag: %q", a)
	}
}

// TestKonflateMarker_TagNeverBreaksTheHTMLComment: CommentTag/StatusCheckName
// are operator config, not PR content, but a tag containing "-->" would close
// the hidden comment early and leak into the rendered summary. Hashing the tag
// makes that structurally impossible (hex digits can't produce "-->").
func TestKonflateMarker_TagNeverBreaksTheHTMLComment(t *testing.T) {
	t.Parallel()
	got := konflateMarker(1, "prod --> <script>alert(1)</script>")
	want := "<!-- konflate:pr-1:"
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, " -->") {
		t.Fatalf("konflateMarker = %q, want a marker shaped %q...%q", got, want, " -->")
	}
	if body := strings.TrimSuffix(strings.TrimPrefix(got, want), " -->"); body == "" || !isHex(body) {
		t.Errorf("embedded tag is not hex-only, HTML-comment-breakout is possible: %q", body)
	}
}
