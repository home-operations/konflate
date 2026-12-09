package engine

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// TestRemoveLegacyCacheLayout covers the upgrade migration: the kustomize stage
// cache of flate <= 0.3.3 and the per-kind layout of flate <= 0.6 are removed
// once at startup, while flate's current `oci` store, its lock, and konflate's
// own `repos` subtree are untouched. A root without any legacy tree is a
// silent no-op.
func TestRemoveLegacyCacheLayout(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))

	t.Run("removes only the legacy trees", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		legacy := []string{"stage/ab/abcd", "sources/slug/hash", "baselines/rev", "blobs/sha256/ab", "refs/x", "git-mirrors/repo", "helm-tmp/t", "render/helm/ab/abcd"}
		keep := []string{"oci/blobs/sha256", "oci/git/gen", "repos/key/mirror.git", "repos/key/state"}
		for _, p := range slices.Concat(legacy, keep) {
			if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, p, "f"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "oci.lock"), nil, 0o644); err != nil {
			t.Fatal(err)
		}

		RemoveLegacyCacheLayout(dir, log)

		for _, name := range legacyCacheDirs {
			if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Errorf("legacy tree %s still present (err=%v)", name, err)
			}
		}
		for _, p := range append(keep, "oci.lock") {
			if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
				t.Errorf("current cache entry %s was disturbed: %v", p, err)
			}
		}
	})

	t.Run("no-op without legacy trees", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		RemoveLegacyCacheLayout(dir, log) // must not create or fail anything
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Errorf("no-op run materialized entries %v (err=%v)", entries, err)
		}
	})
}

// writeStore lays out a fake flate store under dir whose index is indexBytes
// long, plus the lock file and konflate subtree that must survive a discard.
func writeStore(t *testing.T, dir string, indexBytes int) {
	t.Helper()
	for _, p := range []string{"oci/blobs/sha256", "repos/key/state"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "oci", "index.json"), bytes.Repeat([]byte("x"), indexBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"oci/blobs/sha256/ab", "oci.lock", "repos/key/state/1.json"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// holdStoreLock takes flate's store lock the way a render's cache owner does,
// until the test ends.
func holdStoreLock(t *testing.T, dir string) {
	t.Helper()
	lock := flock.New(filepath.Join(dir, "oci.lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatalf("lock the store: locked=%v err=%v", locked, err)
	}
	t.Cleanup(func() { _ = lock.Close() })
}

// TestDiscardOversizedStore covers when flate's store may be discarded: only
// when its index exceeds the limit and no render holds flate's store lock,
// and then only the store moves, whole, while the lock file and konflate's
// own subtree stay put.
func TestDiscardOversizedStore(t *testing.T) {
	t.Parallel()
	const limit = 64

	t.Run("oversized store is moved out whole", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeStore(t, dir, limit+1)
		trash, size, err := discardOversizedStore(dir, limit)
		if err != nil || trash == "" {
			t.Fatalf("store kept: trash=%q err=%v", trash, err)
		}
		if size != limit+1 {
			t.Errorf("index size = %d, want %d", size, limit+1)
		}
		if exists(filepath.Join(dir, "oci")) {
			t.Error("store still in the cache dir")
		}
		if !exists(filepath.Join(trash, "oci", "blobs", "sha256", "ab")) {
			t.Error("discarded store is incomplete")
		}
		for _, p := range []string{"oci.lock", "repos/key/state/1.json"} {
			if !exists(filepath.Join(dir, p)) {
				t.Errorf("%s was disturbed", p)
			}
		}
		// The lock is released again, so flate can reopen the store.
		holdStoreLock(t, dir)
	})

	for name, setup := range map[string]func(t *testing.T, dir string){
		"store at the limit":               func(t *testing.T, dir string) { writeStore(t, dir, limit) },
		"no store yet":                     func(*testing.T, string) {},
		"oversized store a render holds":   func(t *testing.T, dir string) { writeStore(t, dir, limit+1); holdStoreLock(t, dir) },
		"oversized store behind a symlink": symlinkedStore(limit + 1),
	} {
		t.Run(name+" is kept", func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			setup(t, dir)
			before, _ := os.ReadDir(dir)
			trash, _, err := discardOversizedStore(dir, limit)
			if trash != "" {
				t.Fatalf("store discarded to %s (err=%v)", trash, err)
			}
			if after, _ := os.ReadDir(dir); len(after) != len(before) {
				t.Errorf("cache dir entries changed: %v -> %v", before, after)
			}
		})
	}

	t.Run("a symlinked store is reported", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		symlinkedStore(limit+1)(t, dir)
		if _, _, err := discardOversizedStore(dir, limit); err == nil {
			t.Error("no error for a store that can't be trimmed")
		}
	})

	t.Run("a store it can't move aside is kept and reported", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root can write to the read-only cache dir")
		}
		dir := t.TempDir()
		writeStore(t, dir, limit+1)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		if trash, _, err := discardOversizedStore(dir, limit); trash != "" || err == nil {
			t.Errorf("trash=%q err=%v, want no trash and an error", trash, err)
		}
		if !exists(filepath.Join(dir, "oci", "index.json")) {
			t.Error("store moved")
		}
	})

	t.Run("empty cache dir is a no-op", func(t *testing.T) {
		t.Parallel()
		if trash, _, err := discardOversizedStore("", limit); trash != "" || err != nil {
			t.Errorf("trash=%q err=%v", trash, err)
		}
	})
}

// symlinkedStore lays out an oversized store elsewhere and links
// <dir>/oci to it.
func symlinkedStore(indexBytes int) func(t *testing.T, dir string) {
	return func(t *testing.T, dir string) {
		t.Helper()
		target := t.TempDir()
		writeStore(t, target, indexBytes)
		if err := os.Symlink(filepath.Join(target, "oci"), filepath.Join(dir, "oci")); err != nil {
			t.Fatal(err)
		}
	}
}

// waitGone polls until no discarded store is left under dir.
func waitGone(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, _ := os.ReadDir(dir)
		left := slices.DeleteFunc(entries, func(e os.DirEntry) bool { return !strings.HasPrefix(e.Name(), discardedStorePrefix) })
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("discarded stores not deleted: %v", left)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPruneRenderCache covers the startup pass: an oversized store and any
// discarded store an earlier process left half-deleted are both gone soon
// after, while a store under the limit is kept. The cache dir name holds glob
// metacharacters on purpose.
func TestPruneRenderCache(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	cacheDir := func(t *testing.T) string {
		dir := filepath.Join(t.TempDir(), "cache[1]")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("discards oversized store and leftovers", func(t *testing.T) {
		t.Parallel()
		dir := cacheDir(t)
		writeStore(t, dir, renderStoreIndexLimit+1)
		if err := os.MkdirAll(filepath.Join(dir, discardedStorePrefix+"123", "oci", "blobs"), 0o755); err != nil {
			t.Fatal(err)
		}

		PruneRenderCache(dir, log)

		if exists(filepath.Join(dir, "oci")) {
			t.Error("oversized store kept")
		}
		waitGone(t, dir)
		if !exists(filepath.Join(dir, "repos", "key", "state", "1.json")) {
			t.Error("konflate state was disturbed")
		}
	})

	t.Run("keeps a store under the limit", func(t *testing.T) {
		t.Parallel()
		dir := cacheDir(t)
		writeStore(t, dir, 128)
		PruneRenderCache(dir, log)
		if !exists(filepath.Join(dir, "oci", "index.json")) {
			t.Error("store under the limit was discarded")
		}
	})

	t.Run("lists no discarded stores while the store is locked", func(t *testing.T) {
		t.Parallel()
		dir := cacheDir(t)
		pending := filepath.Join(dir, discardedStorePrefix+"123")
		if err := os.Mkdir(pending, 0o755); err != nil {
			t.Fatal(err)
		}
		holdStoreLock(t, dir)
		if got, err := discardedStores(dir); len(got) != 0 || err != nil {
			t.Errorf("listed %v (err=%v) while another process held the store", got, err)
		}
	})

	t.Run("no cache dir yet", func(t *testing.T) {
		t.Parallel()
		if got, err := discardedStores(filepath.Join(t.TempDir(), "missing")); len(got) != 0 || err != nil {
			t.Errorf("got %v, err=%v", got, err)
		}
	})
}

// TestTrimRenderCache pins the between-renders trim: nothing happens while a
// render holds flate's store lock, an oversized store is discarded once it is
// released, and a store that can't be trimmed doesn't fail the render path.
func TestTrimRenderCache(t *testing.T) {
	t.Parallel()

	t.Run("waits for the store lock", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeStore(t, dir, renderStoreIndexLimit+1)
		e := &flateEngine{cacheDir: dir}

		lock := flock.New(filepath.Join(dir, "oci.lock"))
		if locked, err := lock.TryLock(); err != nil || !locked {
			t.Fatalf("lock the store: locked=%v err=%v", locked, err)
		}
		e.trimRenderCache()
		if !exists(filepath.Join(dir, "oci", "index.json")) {
			t.Fatal("store discarded while a render held it")
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}

		e.trimRenderCache()
		if exists(filepath.Join(dir, "oci")) {
			t.Error("oversized store kept after the last render released it")
		}
		waitGone(t, dir)
	})

	t.Run("a store it can't trim is left alone", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		symlinkedStore(renderStoreIndexLimit+1)(t, dir)
		e := &flateEngine{cacheDir: dir}
		e.trimRenderCache()
		e.trimRenderCache()
		if !e.trimFailed.Load() {
			t.Error("failure not recorded")
		}
		if !exists(filepath.Join(dir, "oci", "index.json")) {
			t.Error("symlinked store changed")
		}

		// After a trim succeeds, the next failure is logged again.
		if err := os.Remove(filepath.Join(dir, "oci")); err != nil {
			t.Fatal(err)
		}
		writeStore(t, dir, renderStoreIndexLimit+1)
		e.trimRenderCache()
		if e.trimFailed.Load() {
			t.Error("failure still recorded after a successful trim")
		}
		waitGone(t, dir)
	})
}
