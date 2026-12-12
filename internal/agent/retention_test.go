package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/carlosprados/keystone/internal/recipe"
)

// TestHistoryKeepsTheNewestVersionsOfWhatIsDeployed: newest first, no
// duplicates, going back moves a version to the front, and a recipe the plan
// no longer uses keeps nothing.
func TestHistoryKeepsTheNewestVersionsOfWhatIsDeployed(t *testing.T) {
	hist := map[string][]string{}
	var retained map[string][]string
	for _, step := range []struct {
		current map[string]string
		keep    map[string]int
		want    map[string][]string
	}{
		{map[string]string{"app": "1", "tool": "a"}, map[string]int{"app": 2, "tool": 2}, map[string][]string{}},
		{map[string]string{"app": "2", "tool": "a"}, map[string]int{"app": 2, "tool": 2}, map[string][]string{"app": {"1"}}},
		{map[string]string{"app": "3", "tool": "a"}, map[string]int{"app": 2, "tool": 2}, map[string][]string{"app": {"2", "1"}}},
		{map[string]string{"app": "4", "tool": "a"}, map[string]int{"app": 2, "tool": 2}, map[string][]string{"app": {"3", "2"}}},
		{map[string]string{"app": "2"}, map[string]int{"app": 2}, map[string][]string{"app": {"4", "3"}}},
		{map[string]string{"app": "2"}, map[string]int{"app": 0}, map[string][]string{}},
	} {
		hist, retained = updateHistory(hist, step.current, step.keep)
		if !reflect.DeepEqual(retained, step.want) {
			t.Fatalf("current %v keep %v: retained %v, want %v", step.current, step.keep, retained, step.want)
		}
	}
	if _, ok := hist["tool"]; ok {
		t.Error("a recipe out of the plan kept its history")
	}
}

// TestEachRecipeKeepsItsOwnNumberOfVersions: a large build that keeps none
// and a small tool that keeps three, updated together, each to its own N.
func TestEachRecipeKeepsItsOwnNumberOfVersions(t *testing.T) {
	keep := map[string]int{"big": 0, "tool": 3}
	hist := map[string][]string{}
	var retained map[string][]string
	for _, v := range []string{"1", "2", "3", "4", "5"} {
		hist, retained = updateHistory(hist, map[string]string{"big": v, "tool": v}, keep)
	}
	if want := map[string][]string{"tool": {"4", "3", "2"}}; !reflect.DeepEqual(retained, want) {
		t.Fatalf("retained %v, want %v", retained, want)
	}
	if want := []string{"5"}; !reflect.DeepEqual(hist["big"], want) {
		t.Errorf("big's history %v, want %v", hist["big"], want)
	}
}

// TestARecipesKeepVersionsOverridesTheAgent: after real applies through
// collectAfterApply, a recipe that declares keep_versions keeps that many
// working directories, one that declares 0 keeps none, and one that declares
// nothing keeps the agent's --keep-versions.
func TestARecipesKeepVersionsOverridesTheAgent(t *testing.T) {
	chdir(t, t.TempDir())
	a := &Agent{keepVersions: 1}
	n := func(i int) *int { return &i }
	recipes := map[string]*int{"own": n(2), "none": n(0), "default": nil}

	for _, v := range []string{"1", "2", "3", "4"} {
		running := map[string]*recipe.Recipe{}
		for name, keep := range recipes {
			if err := os.MkdirAll(filepath.Join(componentsRoot, name, v), 0o755); err != nil {
				t.Fatal(err)
			}
			r := &recipe.Recipe{}
			r.Metadata.Name, r.Metadata.Version = name, v
			r.Lifecycle.Install.KeepVersions = keep
			running[name] = r
		}
		a.collectAfterApply(nil, running)
	}

	for name, want := range map[string][]string{
		"own":     {"2", "3", "4"},
		"none":    {"4"},
		"default": {"3", "4"},
	} {
		entries, err := os.ReadDir(filepath.Join(componentsRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s kept working directories %v, want %v", name, got, want)
		}
	}
}

// TestTheBudgetDropsTheOldestKeptVersionWhole: over the budget, the oldest
// kept version goes, cache and working directory together, and the plan in
// force is never a candidate however far over the budget it is alone.
func TestTheBudgetDropsTheOldestKeptVersionWhole(t *testing.T) {
	root := t.TempDir()
	arts, comps := filepath.Join(root, "artifacts"), filepath.Join(root, "components")
	put := func(dir string, size int) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "payload"), strings.Repeat("x", size))
	}
	for _, v := range []string{"3", "2", "1"} {
		put(filepath.Join(arts, "app", v), 100)
		put(filepath.Join(comps, "app", v), 100)
	}

	// 300 in the cache, 200 in kept working directories: 500.
	got := fitRetainedToBudget(arts, comps, map[string][]string{"app": {"2", "1"}}, 350)
	if want := map[string][]string{"app": {"2"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	for _, dir := range []string{filepath.Join(arts, "app", "1"), filepath.Join(comps, "app", "1")} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s survived the drop of version 1", dir)
		}
	}

	got = fitRetainedToBudget(arts, comps, map[string][]string{"app": {"2"}}, 10)
	if len(got) != 0 {
		t.Fatalf("kept %v under a budget the plan in force alone exceeds", got)
	}
	if _, err := os.Stat(filepath.Join(comps, "app", "3")); err != nil {
		t.Errorf("the plan in force lost its working directory: %v", err)
	}
}

// TestAKeptVersionComesBackWithoutNetwork: with one version kept, going back
// to it after two updates needs no download, while the version before it is
// gone. The API and the metric say what is kept, with the sha256 of its
// artifacts.
func TestAKeptVersionComesBackWithoutNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	chdir(t, dir)

	var gone atomic.Bool
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gone.Load() {
			http.Error(w, "no network", http.StatusServiceUnavailable)
			return
		}
		fetches.Add(1)
		_, _ = w.Write(tarGz(t, "build.txt", []byte(strings.TrimPrefix(r.URL.Path, "/"))))
	}))
	t.Cleanup(srv.Close)

	sums := map[string]string{}
	planFor := func(version string) string {
		sum := sha256.Sum256(tarGz(t, "build.txt", []byte(version+".tar.gz")))
		sums[version] = hex.EncodeToString(sum[:])
		r := filepath.Join(dir, "svc-"+version+".recipe.toml")
		writeFile(t, r, `
[metadata]
name = "com.example.svc"
version = "`+version+`"

[[artifacts]]
uri = "`+srv.URL+`/`+version+`.tar.gz"
sha256 = "`+sums[version]+`"
unpack = true

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
		p := filepath.Join(dir, "plan-"+version+".toml")
		writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+r+"\"\n")
		return p
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	kept := func(root, version string) bool {
		return exists(filepath.Join(root, "com.example.svc", version))
	}

	a := New(Options{InsecureSkipVerify: true, KeepVersions: 1})
	t.Cleanup(func() { _ = a.Close() })

	for _, v := range []string{"1.0.0", "2.0.0", "3.0.0"} {
		if err := a.ApplyPlan(planFor(v), false); err != nil {
			t.Fatalf("apply %s: %v", v, err)
		}
	}
	if kept(componentsRoot, "1.0.0") || kept("runtime/artifacts", "1.0.0") {
		t.Error("1.0.0 is still on disk with one version kept and two newer ones applied")
	}
	if !kept(componentsRoot, "2.0.0") || !kept("runtime/artifacts", "2.0.0") {
		t.Fatal("2.0.0, the one version to keep, is not on disk")
	}

	gone.Store(true)
	before := fetches.Load()
	if err := a.ApplyPlan(planFor("2.0.0"), false); err != nil {
		t.Fatalf("going back to the kept 2.0.0 without network: %v", err)
	}
	if n := fetches.Load() - before; n != 0 {
		t.Errorf("going back to a kept version downloaded %d times", n)
	}
	b, _ := os.ReadFile(filepath.Join(componentsRoot, "com.example.svc", "2.0.0", "build.txt"))
	if string(b) != "2.0.0.tar.gz" {
		t.Errorf("2.0.0's working directory holds %q", b)
	}

	// 3.0.0 is now the one kept.
	var svc []string
	for _, c := range a.GetComponents() {
		if c.Name != "svc" {
			continue
		}
		for _, rv := range c.Retained {
			svc = append(svc, rv.Version+" "+strings.Join(rv.ArtifactsSHA256, ","))
		}
	}
	if want := []string{"3.0.0 " + sums["3.0.0"]}; !reflect.DeepEqual(svc, want) {
		t.Errorf("components report retained %v, want %v", svc, want)
	}
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var series []string
	for _, mf := range mfs {
		if mf.GetName() != "keystone_component_retained" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			series = append(series, strings.Join(labels, ","))
		}
	}
	if want := []string{"name=svc,version=3.0.0"}; !reflect.DeepEqual(series, want) {
		t.Errorf("keystone_component_retained = %v, want %v", series, want)
	}
}
