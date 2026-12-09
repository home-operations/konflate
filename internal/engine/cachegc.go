package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
)

// legacyCacheDirs are the top-level trees earlier flate versions kept under the
// cache root and the current flate no longer uses: the kustomize stage
// cache of flate <= 0.3.3, and the per-kind layout of flate <= 0.6 (fetched
// sources, baselines, content-addressed blobs and refs, bare git mirrors, Helm
// scratch space, and the persisted Helm render cache). flate >= 0.7 keeps
// everything under one `oci` store, so on a persistent cache volume these
// trees would otherwise sit beside it forever. konflate's own `repos` subtree
// (mirrors and diff state) is not flate's and stays.
var legacyCacheDirs = [...]string{"stage", "sources", "baselines", "blobs", "refs", "git-mirrors", "helm-tmp", "render"}

// RemoveLegacyCacheLayout deletes the legacyCacheDirs present under cacheDir;
// an empty cacheDir is a no-op. flate's current `oci` store is left to
// PruneRenderCache. Size accounting is best-effort — the log line is
// informational; removal proceeds regardless.
func RemoveLegacyCacheLayout(cacheDir string, log *slog.Logger) {
	if cacheDir == "" {
		return
	}
	for _, name := range legacyCacheDirs {
		dir := filepath.Join(cacheDir, name)
		if _, err := os.Stat(dir); err != nil {
			continue // absent (the common case after the first run) or unreadable
		}
		var bytes int64
		_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil //nolint:nilerr // best-effort accounting
			}
			if info, ierr := d.Info(); ierr == nil {
				bytes += info.Size()
			}
			return nil
		})
		if err := os.RemoveAll(dir); err != nil {
			log.Warn("removing legacy cache tree failed", "dir", dir, "error", err)
			continue
		}
		log.Info("removed legacy cache tree left by an earlier flate", "dir", dir, "bytes", bytes)
	}
}

// renderStoreIndexLimit is the size of flate's store index
// (<cacheDir>/oci/index.json) past which konflate discards the whole store.
// flate's SDK has no cache sweep, and it rewrites the whole index on every
// cache write, so a render's CPU, allocation and disk writes grow with the
// index. Past this size a cold render, which fetches only what its PR needs,
// costs less than keeping the store.
const renderStoreIndexLimit = 1 << 20 // 1 MiB

// discardedStorePrefix names the directories a discarded store is moved into
// before it is deleted, so the store is out of flate's way at once even when
// deleting it takes a while.
const discardedStorePrefix = "oci-discarded-"

// PruneRenderCache discards flate's store under cacheDir when its index
// exceeds renderStoreIndexLimit, and deletes stores discarded earlier that are
// still there (see discardedStores). Deletion runs in the background. Call it
// before this process renders; flateEngine trims between renders itself. An
// empty cacheDir is a no-op. It takes no context: nothing in it waits, and a
// deletion the process exits before finishing is picked up at the next start.
func PruneRenderCache(cacheDir string, log *slog.Logger) {
	if cacheDir == "" {
		return
	}
	trash, indexBytes, err := discardOversizedStore(cacheDir, renderStoreIndexLimit)
	switch {
	case err != nil:
		log.Warn("discarding flate's oversized cache failed", "dir", cacheDir, "index_bytes", indexBytes, "error", err)
	case trash != "":
		log.Info("discarded flate cache", "dir", cacheDir, "index_bytes", indexBytes, "limit_bytes", renderStoreIndexLimit)
	}
	discarded, err := discardedStores(cacheDir)
	if err != nil {
		log.Warn("listing discarded flate caches failed", "dir", cacheDir, "error", err)
	}
	if len(discarded) == 0 {
		return
	}
	go func() {
		for _, dir := range discarded {
			removeDiscardedStore(dir, log)
		}
	}()
}

// discardedStores lists the directories discarded stores were moved into
// that are still in cacheDir. It lists them under flate's store lock and
// returns none while the lock is held: the process holding it may have
// created its directory but not yet moved the store into it. As it never
// waits for the lock, it takes no context.
func discardedStores(cacheDir string) ([]string, error) {
	lock := flock.New(filepath.Join(cacheDir, "oci.lock"), flock.SetPermissions(0o600))
	locked, err := lock.TryLock()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil // no cache dir yet
		}
		return nil, fmt.Errorf("engine: lock flate's store: %w", err)
	}
	if !locked {
		return nil, nil
	}
	defer func() { _ = lock.Close() }() // unlocks; the lock file stays for flate
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, fmt.Errorf("engine: list the cache dir: %w", err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), discardedStorePrefix) {
			dirs = append(dirs, filepath.Join(cacheDir, e.Name()))
		}
	}
	return dirs, nil
}

// discardOversizedStore moves flate's store out of cacheDir when its index is
// larger than limit, and returns the directory it was moved into ("" when the
// store was kept) with the index size it saw. The caller deletes that
// directory.
//
// It takes flate's store lock (<cacheDir>/oci.lock) the way `flate cache gc`
// does, and keeps the store when the lock is held: flate holds that lock for as
// long as any render, in this process or another sharing cacheDir, has the
// store open. A store that is a symlink is kept and reported as an error, as
// moving the link would leave its target behind. It takes no context: it never
// waits for the lock, and it runs as cleanup, which has to happen after a
// cancelled render too.
func discardOversizedStore(cacheDir string, limit int64) (string, int64, error) {
	if cacheDir == "" {
		return "", 0, nil
	}
	store := filepath.Join(cacheDir, "oci")
	index := filepath.Join(store, "index.json")
	info, err := os.Stat(index)
	if err != nil || info.Size() <= limit {
		return "", indexSize(info), nil // no store yet, unreadable (flate reports that), or small enough
	}
	if fi, err := os.Lstat(store); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return "", info.Size(), fmt.Errorf("engine: flate's store %s is a symlink", store)
	}
	lock := flock.New(filepath.Join(cacheDir, "oci.lock"), flock.SetPermissions(0o600))
	locked, err := lock.TryLock()
	if err != nil {
		return "", info.Size(), fmt.Errorf("engine: lock flate's store: %w", err)
	}
	if !locked {
		return "", info.Size(), nil // a render has the store open; the last one to close it trims
	}
	defer func() { _ = lock.Close() }() // unlocks; the lock file stays for flate
	// Another process may have trimmed the store before this one got the lock.
	if info, err = os.Stat(index); err != nil || info.Size() <= limit {
		return "", indexSize(info), nil
	}
	trash, err := os.MkdirTemp(cacheDir, discardedStorePrefix)
	if err != nil {
		return "", info.Size(), fmt.Errorf("engine: discard flate's store: %w", err)
	}
	if err := os.Rename(store, filepath.Join(trash, "oci")); err != nil {
		_ = os.Remove(trash) // still empty; PruneRenderCache sweeps it at the next start if this fails too
		return "", info.Size(), fmt.Errorf("engine: discard flate's store: %w", err)
	}
	return trash, info.Size(), nil
}

func indexSize(info fs.FileInfo) int64 {
	if info == nil {
		return 0
	}
	return info.Size()
}

// removeDiscardedStore deletes a store discardOversizedStore moved aside. It
// takes no context: os.RemoveAll can't be cut short, and a deletion the
// process exits before finishing is picked up by PruneRenderCache at the next
// start.
func removeDiscardedStore(dir string, log *slog.Logger) {
	if err := os.RemoveAll(dir); err != nil {
		log.Warn("deleting discarded flate cache failed", "dir", dir, "error", err)
	}
}
