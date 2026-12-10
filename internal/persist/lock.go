package persist

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

// ErrStateDirInUse reports that another process holds the state dir's lock.
var ErrStateDirInUse = errors.New("persist: state dir is in use by another konflate process")

// Lock takes the state dir's lock (<dir>/.lock) for the caller to hold for the
// life of the process; the kernel drops it when the process exits. Two konflate
// processes on one state dir would overwrite each other's records, so the
// second gets ErrStateDirInUse. It takes no context: it only tries the lock,
// so it never waits.
func Lock(dir string) (*flock.Flock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("persist: create state dir: %w", err)
	}
	lock := flock.New(filepath.Join(dir, ".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("persist: lock state dir: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s", ErrStateDirInUse, dir)
	}
	return lock, nil
}
