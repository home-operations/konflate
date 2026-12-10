package persist

import (
	"bytes"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/home-operations/konflate/internal/api"
)

func TestRendersRoundTrip(t *testing.T) {
	t.Parallel()
	writeLedger := func(content string) func(*testing.T, *Store) {
		return func(t *testing.T, p *Store) {
			if err := os.WriteFile(filepath.Join(p.dir, rendersFile), []byte(content), 0o644); err != nil {
				t.Fatalf("write ledger: %v", err)
			}
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, p *Store)
		want  map[int]RenderMark
	}{
		{"no ledger yet", func(*testing.T, *Store) {}, map[int]RenderMark{}},
		{
			name: "saved marks come back",
			setup: func(t *testing.T, p *Store) {
				marks := map[int]RenderMark{1: {HeadSHA: "a", Running: true}, 2: {HeadSHA: "b", Interrupted: 2}}
				if err := p.SaveRenders(marks); err != nil {
					t.Fatalf("SaveRenders: %v", err)
				}
			},
			want: map[int]RenderMark{1: {HeadSHA: "a", Running: true}, 2: {HeadSHA: "b", Interrupted: 2}},
		},
		// A bad ledger must not block startup, and the store writes into the
		// map it returns, so it is never nil.
		{"an unreadable ledger reads as empty", writeLedger("{not json"), map[int]RenderMark{}},
		{"a ledger of null reads as empty", writeLedger("null"), map[int]RenderMark{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newTestStore(t)
			tc.setup(t, p)
			got := p.LoadRenders()
			if got == nil || !maps.Equal(got, tc.want) {
				t.Errorf("LoadRenders = %#v, want %+v", got, tc.want)
			}
		})
	}
}

// TestLoadIgnoresRenderLedger guards the ledger's file name: it shares the
// state dir with the PR records, and Load must not try, and fail, to read it
// as one.
func TestLoadIgnoresRenderLedger(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	p, err := New(t.TempDir(), slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := p.Save(Record{PR: api.PR{Number: 1}, Status: api.JobReady}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := p.SaveRenders(map[int]RenderMark{1: {HeadSHA: "a", Running: true}}); err != nil {
		t.Fatalf("SaveRenders: %v", err)
	}
	if got := p.Load(); len(got) != 1 || got[0].PR.Number != 1 || logged.Len() != 0 {
		t.Fatalf("Load = %+v, logged %q; want only PR #1 and nothing logged", got, logged.String())
	}
}

// TestCleanExit covers the clean-exit record: it is read once, so a crash after
// a clean start is not mistaken for another clean exit.
func TestCleanExit(t *testing.T) {
	t.Parallel()
	p := newTestStore(t)
	if p.TakeCleanExit() {
		t.Fatal("a state dir with no record must not read as a clean exit")
	}
	if err := p.MarkCleanExit(); err != nil {
		t.Fatalf("MarkCleanExit: %v", err)
	}
	if !p.TakeCleanExit() {
		t.Fatal("a recorded clean exit must read as one")
	}
	if p.TakeCleanExit() {
		t.Fatal("a clean exit must be read only once")
	}
}
