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

// TestMemoryStallWatch covers when the watch exits: only once the stall has
// lasted, not for a stall that clears or a read that fails in time. A failed
// read never stops the watch.
func TestMemoryStallWatch(t *testing.T) {
	t.Parallel()
	const sustain = 100 * time.Millisecond
	gap := []string{"0.00", "0.00", "0.00", "0.00", "0.00", "0.00", "0.00", "0.00"}
	cases := []struct {
		name string
		// readings are memory.pressure "full avg10" values, written one every
		// 15 ms ("-" removes the file); the last one stays.
		readings []string
		wantExit bool
		// minLast is how long after the last reading the exit may come at the
		// earliest: a stall has to last again after anything that resets it.
		minLast time.Duration
	}{
		{name: "a lasting stall", readings: []string{"88.00"}, wantExit: true, minLast: sustain},
		{name: "a stall at the threshold", readings: []string{"50.00"}, wantExit: true, minLast: sustain},
		{name: "a stall that clears and returns", readings: append(append([]string{"88.00"}, gap...), "88.00"), wantExit: true, minLast: 80 * time.Millisecond},
		{name: "a stall that a failed read interrupts", readings: []string{"88.00", "-", "-", "-", "-", "-", "-", "-", "-", "88.00"}, wantExit: true, minLast: 80 * time.Millisecond},
		{name: "a stall after failed reads", readings: []string{"-", "-", "-", "88.00"}, wantExit: true, minLast: sustain},
		{name: "no stall", readings: []string{"0.00"}},
		{name: "a stall that clears", readings: []string{"88.00", "88.00", "0.00"}},
		{name: "just under the threshold", readings: []string{"49.99"}},
		{name: "reads that keep failing", readings: []string{"-"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "memory.pressure")
			exited := make(chan int, 1)
			w := &memoryStallWatch{
				path: path, threshold: memoryStallFull, sustain: sustain, every: 10 * time.Millisecond,
				inFlight: func() []int { return []int{3484} },
				exit:     func(code int) { exited <- code },
				log:      discardLog(),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			var last time.Time
			for i, r := range tc.readings {
				if i > 0 {
					time.Sleep(15 * time.Millisecond)
				}
				if i == len(tc.readings)-1 {
					// Taken before the watch can see the last reading, so it
					// can't act on that reading any earlier than this.
					last = time.Now()
				}
				writePressure(t, path, r)
				if i == 0 {
					go func() { w.run(ctx); close(done) }()
				}
			}
			select {
			case code := <-exited:
				if !tc.wantExit || code != 1 {
					t.Fatalf("exited with %d, want exit %v", code, tc.wantExit)
				}
				if early := time.Since(last); early < tc.minLast {
					t.Fatalf("exited %s after the last reading, want at least %s", early, tc.minLast)
				}
			case <-time.After(500 * time.Millisecond):
				if tc.wantExit {
					t.Fatal("the watch never exited on a lasting stall")
				}
				select {
				case <-done:
					t.Fatal("the watch stopped before its context ended")
				default:
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("the watch did not stop when its context ended")
			}
		})
	}
}
