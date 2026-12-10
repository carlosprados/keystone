package agent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/carlosprados/keystone/internal/state"
	"github.com/carlosprados/keystone/internal/store"
)

// TestAPIDIsPinnedToItsProcess: the same PID in another boot, or started at
// another moment, is another process.
func TestAPIDIsPinnedToItsProcess(t *testing.T) {
	id, ok := currentIdentity("self", os.Getpid())
	if !ok || id.BootID == "" || id.StartTicks == 0 {
		t.Fatalf("currentIdentity(self) = %+v, %v", id, ok)
	}
	if !sameProcess(id) {
		t.Fatal("this process is not the process it was a moment ago")
	}
	otherBoot, otherStart := id, id
	otherBoot.BootID = "another-boot"
	otherStart.StartTicks++
	if sameProcess(otherBoot) || sameProcess(otherStart) {
		t.Error("a process from another boot or started at another moment passed for this one")
	}
	if _, ok := currentIdentity("gone", 99999999); ok {
		t.Error("a PID nobody holds has an identity")
	}
}

// TestASurvivorIsOursOnlyAsTheProcessRecorded: with identities recorded, a
// survivor is adopted or signalled only while its PID is still the process
// the previous run started; one recorded without an identity is nobody's.
// Without them (an older snapshot), the previous rule stands.
func TestASurvivorIsOursOnlyAsTheProcessRecorded(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	pid := child.Process.Pid
	id, ok := currentIdentity("api", pid)
	if !ok {
		t.Fatal("no identity for a live child")
	}
	reused := id
	reused.StartTicks++

	a := newStateAgent()
	a.applyUnchanged = map[string]bool{"api": true}
	for _, tc := range []struct {
		name string
		ids  map[string]state.ProcessIdentity
		want int
	}{
		{"the process recorded", map[string]state.ProcessIdentity{"api": id}, pid},
		{"its PID now held by another process", map[string]state.ProcessIdentity{"api": reused}, 0},
		{"recorded without an identity", map[string]state.ProcessIdentity{}, 0},
		{"an older snapshot", nil, pid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.adoptable = map[string]int{"api": pid}
			a.survivorIDs = tc.ids
			if got := a.takeAdoptable("api"); got != tc.want {
				t.Errorf("takeAdoptable = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestAPendingSurvivorKeepsTheIdentityItWasRecordedWith: rewriting the
// snapshot must not pin a survivor's PID to whoever holds it by then.
func TestAPendingSurvivorKeepsTheIdentityItWasRecordedWith(t *testing.T) {
	a := newStateAgent()
	a.stateDir = t.TempDir()
	recorded, ok := currentIdentity("api", os.Getpid())
	if !ok {
		t.Fatal("no identity for this process")
	}
	recorded.StartTicks = 1 // as recorded by the previous run
	a.adoptable = map[string]int{"api": recorded.PID}
	a.survivorIDs = map[string]state.ProcessIdentity{"api": recorded}
	a.comps.Upsert(store.ComponentInfo{Name: "api", State: "stopped"})
	a.comps.Upsert(store.ComponentInfo{Name: "web", State: "running", PID: os.Getpid()})
	a.persistSnapshot()

	b, err := os.ReadFile(filepath.Join(a.stateDir, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	var snap state.Snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		t.Fatal(err)
	}
	if !snap.ProcessesPinned {
		t.Fatal("the snapshot does not say its PIDs are pinned")
	}
	got := survivorIdentities(snap)
	if got["api"].StartTicks != 1 {
		t.Errorf("the pending survivor was re-pinned: %+v", got["api"])
	}
	if !sameProcess(got["web"]) {
		t.Errorf("the supervised process was not pinned to itself: %+v", got["web"])
	}
}
