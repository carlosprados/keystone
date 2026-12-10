package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/carlosprados/keystone/internal/adapter"
)

// TestARejectedApplyLeavesTheStagedPlanOfTheApplyInFlight reproduces what a
// lab saw on three devices: an apply was in flight, a second one arrived and
// was turned away, and the first then failed to promote its plan ("rename
// applied.toml.staging: no such file or directory") and answered "rejected"
// for an update it had installed. The second apply had written the staging
// file and, once rejected, removed it. A dry run arriving then overwrote it,
// and the apply would have promoted the preview.
func TestARejectedApplyLeavesTheStagedPlanOfTheApplyInFlight(t *testing.T) {
	for _, dry := range []bool{false, true} {
		name := "an apply"
		if dry {
			name = "a dry run"
		}
		t.Run(name, func(t *testing.T) {
			chdir(t, t.TempDir())
			a := New(Options{InsecureSkipVerify: true})
			t.Cleanup(func() { _ = a.Close() })

			// The apply in flight: it holds the lock and has staged its plan.
			if err := a.tryAcquireApply(applyByRequest); err != nil {
				t.Fatal(err)
			}
			staged := filepath.Join("runtime", "plans", "applied.toml.staging")
			if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
				t.Fatal(err)
			}
			inFlight := "# the plan being applied\n"
			if err := os.WriteFile(staged, []byte(inFlight), 0o644); err != nil {
				t.Fatal(err)
			}

			err := a.ApplyPlanContent("# another plan\n", dry)
			if !errors.Is(err, adapter.ErrNotReady) {
				t.Fatalf("err = %v, want the apply turned away as busy", err)
			}
			got, rerr := os.ReadFile(staged)
			if rerr != nil {
				t.Fatalf("the staged plan of the apply in flight is gone: %v", rerr)
			}
			if string(got) != inFlight {
				t.Fatalf("the staged plan of the apply in flight was overwritten with %q", got)
			}
			a.releaseApply()
		})
	}
}
