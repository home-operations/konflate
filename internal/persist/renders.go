package persist

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// rendersFile holds the render ledger beside the PR records. It does not end
// in fileSuffix, so Load never reads it as one.
const rendersFile = "renders.json"

// RenderMark is one PR's entry in the render ledger: the head a render of it
// started on, whether that render is still running, and how many renders of
// that head in a row a process exit cut short. A mark still running when the
// process starts again was cut short.
type RenderMark struct {
	HeadSHA     string `json:"headSha"`
	Running     bool   `json:"running,omitempty"`
	Interrupted int    `json:"interrupted,omitempty"`
}

// LoadRenders returns the render ledger by PR number, never nil: empty when
// there is none, and empty (logged) when it can't be read, so a bad file never
// blocks startup. Like Load, it takes no context: it runs once at startup,
// before there is anything to cancel.
func (s *Store) LoadRenders() map[int]RenderMark {
	data, err := os.ReadFile(filepath.Join(s.dir, rendersFile))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Warn("persist: skipping unreadable render ledger", "error", err)
		}
		return map[int]RenderMark{}
	}
	var marks map[int]RenderMark
	if err := json.Unmarshal(data, &marks); err != nil {
		s.log.Warn("persist: skipping unreadable render ledger", "error", err)
		return map[int]RenderMark{}
	}
	if marks == nil { // the file held null
		return map[int]RenderMark{}
	}
	return marks
}

// cleanExitFile records that the last process exited after draining its
// renders, so its marks describe no render cut short by a crash.
const cleanExitFile = "clean-exit"

// MarkCleanExit records a clean exit; call it once every render has finished
// or been cancelled. It takes no context: it runs during shutdown, after the
// context is already cancelled.
func (s *Store) MarkCleanExit() error {
	if err := os.WriteFile(filepath.Join(s.dir, cleanExitFile), nil, 0o644); err != nil {
		return fmt.Errorf("persist: record clean exit: %w", err)
	}
	return nil
}

// TakeCleanExit reports whether the last process recorded a clean exit, and
// removes the record, so a later crash is not mistaken for one. Any failure
// reads as no clean exit. Like LoadRenders, it takes no context: it runs once
// at startup, before there is anything to cancel.
func (s *Store) TakeCleanExit() bool {
	return os.Remove(filepath.Join(s.dir, cleanExitFile)) == nil
}

// SaveRenders writes the render ledger atomically, like Save. Like Save, it
// takes no context: it is a small local write that has to land for the ledger
// to stay true.
func (s *Store) SaveRenders(marks map[int]RenderMark) error {
	data, err := json.Marshal(marks)
	if err != nil {
		return fmt.Errorf("persist: encode render ledger: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, "renders.*.tmp")
	if err != nil {
		return fmt.Errorf("persist: temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // harmless no-op once the rename below succeeds

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("persist: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("persist: close temp: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(s.dir, rendersFile)); err != nil {
		return fmt.Errorf("persist: rename: %w", err)
	}
	return nil
}
