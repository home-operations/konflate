package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writePressure replaces a memory.pressure file with a rename, so a reader
// never sees it half written. full "-" removes it instead, which makes the
// next read fail.
func writePressure(t *testing.T, path, full string) {
	t.Helper()
	if full == "-" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(pressure(full)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func pressure(full string) string {
	return "some avg10=" + full + " avg60=0.00 avg300=0.00 total=1\nfull avg10=" + full + " avg60=0.00 avg300=0.00 total=1\n"
}

func TestParseMemoryStall(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		want    float64
		wantErr bool
	}{
		{"idle", pressure("0.00"), 0, false},
		{"stalled", pressure("88.07"), 88.07, false},
		{"no full line", "some avg10=1.00 avg60=0.00 avg300=0.00 total=1\n", 0, true},
		{"malformed avg10", "full avg10=x avg60=0.00 avg300=0.00 total=1\n", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseMemoryStall(tc.content)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("parseMemoryStall = %v, %v; want %v, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestMemoryPressurePath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "app.slice", "konflate.scope")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	writePressure(t, filepath.Join(scope, "memory.pressure"), "0.00")
	// With PSI disabled the file can exist while every read fails; a
	// directory in its place fails the read the same way.
	if err := os.MkdirAll(filepath.Join(root, "psi-off.scope", "memory.pressure"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, cgroup, want string
	}{
		{"cgroup v2", "0::/app.slice/konflate.scope\n", filepath.Join(scope, "memory.pressure")},
		{"cgroup v2 after v1 controllers", "12:memory:/kubepods/pod1\n0::/app.slice/konflate.scope\n", filepath.Join(scope, "memory.pressure")},
		{"cgroup v2 without PSI", "0::/\n", ""},
		{"cgroup v2 with PSI disabled", "0::/psi-off.scope\n", ""},
		{"cgroup v1", "12:memory:/kubepods/pod1\n1:name=systemd:/kubepods/pod1\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := memoryPressurePath(root, tc.cgroup); got != tc.want {
				t.Errorf("memoryPressurePath = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMemoryStallWatch_Check covers when a stall counts as lasting, reading by
// reading on a clock the test sets: only once full avg10 has stayed at or
// above the threshold for the whole window, with a reading below it or a
// failed read starting the window over.
func TestMemoryStallWatch_Check(t *testing.T) {
	t.Parallel()
	const sustain = 10 * time.Second
	type reading struct {
		at   time.Duration // since the first reading
		full string        // "full avg10"; "-" removes the file, so the read fails
	}
	cases := []struct {
		name     string
		readings []reading
		exitAt   int // index of the reading check reports the stall at; -1 = none
	}{
		{"a lasting stall", []reading{{0, "88.00"}, {5 * time.Second, "88.00"}, {9 * time.Second, "88.00"}, {10 * time.Second, "88.00"}}, 3},
		{"a stall at the threshold", []reading{{0, "50.00"}, {10 * time.Second, "50.00"}}, 1},
		{"just under the threshold", []reading{{0, "49.99"}, {10 * time.Second, "49.99"}, {20 * time.Second, "49.99"}}, -1},
		{"no stall", []reading{{0, "0.00"}, {30 * time.Second, "0.00"}}, -1},
		{"a stall that clears", []reading{{0, "88.00"}, {9 * time.Second, "88.00"}, {10 * time.Second, "0.00"}, {12 * time.Second, "0.00"}}, -1},
		{
			name:     "a stall that clears and returns",
			readings: []reading{{0, "88.00"}, {6 * time.Second, "0.00"}, {8 * time.Second, "88.00"}, {16 * time.Second, "88.00"}, {18 * time.Second, "88.00"}},
			exitAt:   4,
		},
		{
			name:     "a stall that a failed read interrupts",
			readings: []reading{{0, "88.00"}, {6 * time.Second, "-"}, {8 * time.Second, "88.00"}, {16 * time.Second, "88.00"}, {18 * time.Second, "88.00"}},
			exitAt:   4,
		},
		{"a stall after failed reads", []reading{{0, "-"}, {2 * time.Second, "-"}, {4 * time.Second, "88.00"}, {14 * time.Second, "88.00"}}, 3},
		{"reads that keep failing", []reading{{0, "-"}, {10 * time.Second, "-"}, {20 * time.Second, "-"}}, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "memory.pressure")
			w := &memoryStallWatch{
				path: path, threshold: memoryStallFull, sustain: sustain,
				inFlight: func() []int { return []int{3484} }, log: discardLog(),
			}
			start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
			got := -1
			for i, r := range tc.readings {
				writePressure(t, path, r.full)
				if w.check(start.Add(r.at)) {
					got = i
					break
				}
			}
			if got != tc.exitAt {
				t.Errorf("stall reported at reading %d, want %d", got, tc.exitAt)
			}
		})
	}
}

// TestMemoryStallWatch_Run covers the watch's loop: it exits the process with
// status 1 on a stall that lasts, keeps watching through failed reads, and
// stops when its context ends.
func TestMemoryStallWatch_Run(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		full     string // the pressure file's "full avg10" throughout; "-" = no file
		wantExit bool
	}{
		{"a lasting stall", "88.00", true},
		{"no stall", "0.00", false},
		{"reads that keep failing", "-", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "memory.pressure")
			writePressure(t, path, tc.full)
			exited := make(chan int, 1)
			w := &memoryStallWatch{
				path: path, threshold: memoryStallFull, sustain: 0, every: time.Millisecond,
				inFlight: func() []int { return nil },
				exit:     func(code int) { exited <- code },
				log:      discardLog(),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { w.run(ctx); close(done) }()
			if tc.wantExit {
				select {
				case code := <-exited:
					if code != 1 {
						t.Fatalf("exited with %d, want 1", code)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the watch never exited on a lasting stall")
				}
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the watch kept running after it exited the process")
				}
				return
			}
			// Many reads later, the watch has neither exited nor stopped.
			time.Sleep(50 * time.Millisecond)
			select {
			case code := <-exited:
				t.Fatalf("exited with %d, want no exit", code)
			case <-done:
				t.Fatal("the watch stopped before its context ended")
			default:
			}
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the watch did not stop when its context ended")
			}
		})
	}
}
