package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type scriptedLiveness struct {
	answers []struct {
		alive bool
		err   error
	}
	asks int
}

func (s *scriptedLiveness) Alive(context.Context, Handle) (bool, error) {
	a := s.answers[min(s.asks, len(s.answers)-1)]
	s.asks++
	return a.alive, a.err
}

func answers(pairs ...any) *scriptedLiveness {
	s := &scriptedLiveness{}
	for i := 0; i < len(pairs); i += 2 {
		err, _ := pairs[i+1].(error)
		s.answers = append(s.answers, struct {
			alive bool
			err   error
		}{pairs[i].(bool), err})
	}
	return s
}

// A failed exit watch is not an exit. The CLI's "wait" killed, the daemon or
// containerd restarting: each used to be read as the container exiting, and
// the supervision loop killed a healthy container and started another.
func TestALostWatchIsNotAnExit(t *testing.T) {
	old := watchRetryDelay
	watchRetryDelay = time.Millisecond
	t.Cleanup(func() { watchRetryDelay = old })
	h := &CLIHandle{name: "c", containerID: "abc"}
	quiet := func(string, ...any) {}
	watchErr := errors.New("exit status 143")

	for _, tc := range []struct {
		name   string
		lc     *scriptedLiveness
		resume bool
	}{
		{"still running: watch again", answers(true, nil), true},
		{"definitely gone: it exited", answers(false, nil), false},
		{"runtime down, then running: watch again", answers(false, errors.New("daemon down"), true, nil), true},
		{"runtime down, then gone: it exited", answers(false, errors.New("daemon down"), false, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stillRunningAfterWatchError(context.Background(), tc.lc, h, watchErr, quiet); got != tc.resume {
				t.Errorf("resume = %v, want %v", got, tc.resume)
			}
		})
	}

	t.Run("runtime never answers: waits, and stops when told to", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		lc := answers(false, errors.New("daemon down"))
		if stillRunningAfterWatchError(ctx, lc, h, watchErr, quiet) {
			t.Error("resumed with no answer at all")
		}
		if lc.asks < 2 {
			t.Errorf("asked %d time(s): an error must be retried, not read as dead", lc.asks)
		}
	})
}

// TestCLIAliveReadsTheCLI runs Alive against a fake container CLI.
func TestCLIAliveReadsTheCLI(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		alive, isErr bool
	}{
		{"running", `echo true`, true, false},
		{"exited", `echo false`, false, false},
		{"removed", `echo "Error: No such object: abc" >&2; exit 1`, false, false},
		{"daemon down", `echo "Cannot connect to the Docker daemon" >&2; exit 1`, false, true},
		{"unexpected answer", `echo maybe`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := filepath.Join(t.TempDir(), "docker")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			r := &CLIRunner{cli: cli}
			alive, err := r.Alive(context.Background(), &CLIHandle{containerID: "abc"})
			if alive != tc.alive || (err != nil) != tc.isErr {
				t.Errorf("Alive = %v, %v; want %v, error %v", alive, err, tc.alive, tc.isErr)
			}
		})
	}
}
