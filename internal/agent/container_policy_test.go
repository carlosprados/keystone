package agent

import (
	"errors"
	"strings"
	"testing"

	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/recipe"
)

func TestContainerHostAccessNamesWhatReachesTheHost(t *testing.T) {
	t.Setenv("KS_TEST_ETC", "/etc")
	mount := func(src, typ string) recipe.ContainerMount {
		return recipe.ContainerMount{Source: src, Target: "/x", Type: typ}
	}
	ro := func(src string) recipe.ContainerMount {
		return recipe.ContainerMount{Source: src, Target: "/x", ReadOnly: true}
	}
	for _, tc := range []struct {
		name string
		c    recipe.ContainerConfig
		want []string
	}{
		{"an ordinary container", recipe.ContainerConfig{Image: "a",
			Mounts: []recipe.ContainerMount{mount("/srv/data", ""), mount("/etcetera", "bind"), mount("cache", "volume"), mount("/etc", "tmpfs")}}, nil},
		{"privileged", recipe.ContainerConfig{Image: "a", Privileged: true}, []string{"privileged"}},
		{"host network", recipe.ContainerConfig{Image: "a", NetworkMode: "host"}, []string{"network_mode"}},
		{"the runtime socket", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("/var/run/docker.sock", "")}}, []string{"docker.sock"}},
		{"under /etc, read-only or not, through a variable", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("${KS_TEST_ETC}/ssl", "bind")}}, []string{"/etc/ssl"}},
		{"the root", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("/", "")}}, []string{"root"}},
		{"a writable /etc/hosts", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("/etc/hosts", "")}}, []string{"/etc"}},
		{"what edge containers mount", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{
			ro("/etc/localtime"), ro("/etc/resolv.conf"), mount("/dev/ttyUSB0", ""), mount("/dev/i2c-1", ""), ro("/sys/class/thermal")}}, nil},
		{"every device", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("/dev", "")}}, []string{"every device"}},
		{"a disk", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("/dev/mmcblk0", "")}}, []string{"storage"}},
		{"a writable /sys", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{mount("/sys/class/gpio", "")}}, []string{"writable kernel"}},
		{"all of /proc, read-only", recipe.ContainerConfig{Image: "a", Mounts: []recipe.ContainerMount{ro("/proc")}}, []string{"kernel interface"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := containerHostAccess(containerRecipe(tc.c, recipe.Health{}))
			if len(got) != len(tc.want) {
				t.Fatalf("found %q, want %d findings like %q", got, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("finding %q does not name %q", got[i], w)
				}
			}
		})
	}
	process := &recipe.Recipe{}
	process.Lifecycle.Run.Container.Privileged = true
	if got := containerHostAccess(process); got != nil {
		t.Errorf("a process recipe was judged as a container: %q", got)
	}
}

const privilegedRecipe = `
[metadata]
name = "com.test.probe"
version = "1.0.0"

[lifecycle.run]
type = "container"

[lifecycle.run.container]
image = "alpine:3"
privileged = true
`

// TestAStrictAgentRefusesAHostReachingContainer: before anything stops, as
// invalid input, so a dry run shows it; a permissive one lets it through.
func TestAStrictAgentRefusesAHostReachingContainer(t *testing.T) {
	chdir(t, t.TempDir())
	writeFile(t, "probe.toml", privilegedRecipe)
	plan := "[[components]]\nname = \"probe\"\nrecipe = \"probe.toml\"\n"

	strict := New(Options{InsecureSkipVerify: true, ContainerPolicy: ContainerPolicyStrict})
	t.Cleanup(func() { _ = strict.Close() })
	_, err := strict.PreviewPlanContent(plan)
	if !errors.Is(err, adapter.ErrInvalidInput) || !strings.Contains(err.Error(), "privileged") {
		t.Fatalf("strict: err = %v, want an invalid-input refusal naming privileged", err)
	}
	if err := strict.checkContainerPolicy("probe", mustRecipe(t, "probe.toml"), false); err == nil {
		t.Error("strict: a component start was not refused")
	}

	permissive := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = permissive.Close() })
	if _, err := permissive.PreviewPlanContent(plan); err != nil {
		t.Fatalf("permissive: %v", err)
	}
}

// TestThePreviousPlanIsNotJudgedByTodaysPolicy: a rollback compares state
// versions against the previous plan, which must still load when today's
// checks would refuse it.
func TestThePreviousPlanIsNotJudgedByTodaysPolicy(t *testing.T) {
	chdir(t, t.TempDir())
	writeFile(t, "probe.toml", privilegedRecipe)
	writeFile(t, "old.toml", "[[components]]\nname = \"probe\"\nrecipe = \"probe.toml\"\n")
	a := New(Options{InsecureSkipVerify: true, ContainerPolicy: ContainerPolicyStrict})
	t.Cleanup(func() { _ = a.Close() })
	desired, err := a.loadPlannedState("old.toml")
	if err != nil {
		t.Fatalf("the previous plan did not load: %v", err)
	}
	if _, unchecked := a.stateMigrationBlockers("old.toml", desired); len(unchecked) != 0 {
		t.Errorf("unchecked = %q: the previous plan could not be read", unchecked)
	}
}

func mustRecipe(t *testing.T, path string) *recipe.Recipe {
	t.Helper()
	r, err := recipe.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
