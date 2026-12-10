package agent

import (
	"strings"
	"testing"

	"github.com/carlosprados/keystone/internal/recipe"
)

func containerRecipe(c recipe.ContainerConfig, h recipe.Health) *recipe.Recipe {
	r := &recipe.Recipe{}
	r.Lifecycle.Run.Type = "container"
	r.Lifecycle.Run.Container = c
	r.Lifecycle.Run.Health = h
	return r
}

// TestValidateRunShapeRejectsBothHealthForms: check and exec say the same thing
// two ways, and silently preferring one would make the other a no-op.
func TestValidateRunShapeRejectsBothHealthForms(t *testing.T) {
	r := containerRecipe(
		recipe.ContainerConfig{Image: "app:sha-abc"},
		recipe.Health{Check: "cmd:true", Exec: []string{"/app", "healthcheck"}},
	)

	err := validateRunShape(r)
	if err == nil || !strings.Contains(err.Error(), "declare one") {
		t.Fatalf("expected a refusal naming the conflict, got %v", err)
	}
}

// TestValidateRunShapeRejectsAliasesOnContainerd guards the project rule that a
// declaration is honoured or refused: CNI has no alias, so accepting the field
// would strand a sibling on a name that never resolves.
func TestValidateRunShapeRejectsAliasesOnContainerd(t *testing.T) {
	r := containerRecipe(recipe.ContainerConfig{
		Image:          "app:sha-abc",
		Runtime:        "containerd",
		NetworkMode:    "rotaflux-net",
		NetworkAliases: []string{"solver"},
	}, recipe.Health{})

	err := validateRunShape(r)
	if err == nil || !strings.Contains(err.Error(), "containerd") {
		t.Fatalf("expected a refusal naming the runtime, got %v", err)
	}
}

// TestValidateRunShapeRejectsUserDefinedNetworkOnContainerd covers the silent
// failure that motivated the check: containerd only branches on host and
// bridge, so a named network falls through both and the container starts on an
// empty network namespace without an error.
func TestValidateRunShapeRejectsUserDefinedNetworkOnContainerd(t *testing.T) {
	r := containerRecipe(recipe.ContainerConfig{
		Image:       "app:sha-abc",
		Runtime:     "containerd",
		NetworkMode: "rotaflux-net",
	}, recipe.Health{})

	err := validateRunShape(r)
	if err == nil || !strings.Contains(err.Error(), "rotaflux-net") {
		t.Fatalf("expected a refusal naming the network, got %v", err)
	}
}

// TestValidateRunShapeAcceptsCNIModesOnContainerd: the three modes CNI does
// know must keep working.
func TestValidateRunShapeAcceptsCNIModesOnContainerd(t *testing.T) {
	for _, mode := range []string{"", "bridge", "host", "none"} {
		r := containerRecipe(recipe.ContainerConfig{
			Image:       "app:sha-abc",
			Runtime:     "containerd",
			NetworkMode: mode,
		}, recipe.Health{})

		if err := validateRunShape(r); err != nil {
			t.Errorf("network_mode=%q: expected it to be accepted, got %v", mode, err)
		}
	}
}

// TestValidateRunShapeRejectsAliasesWithoutUserDefinedNetwork: the default
// bridge, host and none have no embedded resolver, and the CLI rejects the flag
// there anyway.
func TestValidateRunShapeRejectsAliasesWithoutUserDefinedNetwork(t *testing.T) {
	for _, mode := range []string{"", "bridge", "host", "none"} {
		r := containerRecipe(recipe.ContainerConfig{
			Image:          "app:sha-abc",
			Runtime:        "docker",
			NetworkMode:    mode,
			NetworkAliases: []string{"solver"},
		}, recipe.Health{})

		if err := validateRunShape(r); err == nil {
			t.Errorf("network_mode=%q: expected a refusal, got nil", mode)
		}
	}
}

// TestValidateRunShapeAcceptsTheRotafluxShape is the case that motivated all of
// this: a named network, an alias and a probe with no shell behind it.
func TestValidateRunShapeAcceptsTheRotafluxShape(t *testing.T) {
	r := containerRecipe(recipe.ContainerConfig{
		Image:          "registry.lab.enredando.me:5000/rotaflux:sha-abc1234",
		Runtime:        "docker",
		NetworkMode:    "rotaflux-net",
		NetworkAliases: []string{"solver-service"},
	}, recipe.Health{Exec: []string{"/rotaflux", "healthcheck"}})

	if err := validateRunShape(r); err != nil {
		t.Fatalf("expected the recipe to be accepted, got %v", err)
	}
}

// TestValidateRunShapeRejectsAliasesOnProcess: a container-only field on a
// process component would be read as configuration that does nothing.
func TestValidateRunShapeRejectsAliasesOnProcess(t *testing.T) {
	r := &recipe.Recipe{}
	r.Lifecycle.Run.Type = "process"
	r.Lifecycle.Run.Container.NetworkAliases = []string{"solver"}

	if err := validateRunShape(r); err == nil {
		t.Fatal("expected a refusal for network_aliases on a process component")
	}
}

// TestValidateRunShapeRejectsUnenforcedLimits: memory_limit and cpu_quota under
// [resources] were parsed and applied to nothing, for processes and containers
// alike. A recipe declaring a 256M limit ran unbounded. Refused by name now;
// open_files, which is enforced, still passes.
func TestValidateRunShapeRejectsUnenforcedLimits(t *testing.T) {
	for name, set := range map[string]func(*recipe.Recipe){
		"memory_limit": func(r *recipe.Recipe) { r.Resources.MemoryLimit = "256M" },
		"cpu_quota":    func(r *recipe.Recipe) { r.Resources.CPUQuota = 50000 },
	} {
		t.Run(name, func(t *testing.T) {
			r := &recipe.Recipe{}
			r.Lifecycle.Run.Exec.Command = "/bin/true"
			set(r)
			err := validateRunShape(r)
			if err == nil || !strings.Contains(err.Error(), "not enforced") {
				t.Fatalf("expected a refusal, got %v", err)
			}
		})
	}

	r := &recipe.Recipe{}
	r.Lifecycle.Run.Exec.Command = "/bin/true"
	r.Resources.OpenFiles = 1024
	if err := validateRunShape(r); err != nil {
		t.Errorf("open_files is enforced and must be accepted: %v", err)
	}
}

// TestValidateRunShapeRejectsLimitsNoRuntimeCanApply: a period with no quota
// limits nothing, and swap is memory plus swap, which runtimes refuse without a
// memory limit. Refused rather than passed on to fail, or not, later.
func TestValidateRunShapeRejectsLimitsNoRuntimeCanApply(t *testing.T) {
	for name, res := range map[string]recipe.ContainerResources{
		"period without quota": {CPUPeriod: 100000},
		"swap without memory":  {MemorySwap: 1024},
	} {
		t.Run(name, func(t *testing.T) {
			r := containerRecipe(recipe.ContainerConfig{Image: "app:sha-abc", Resources: res}, recipe.Health{})
			if err := validateRunShape(r); err == nil {
				t.Fatal("accepted a limit that cannot take effect")
			}
		})
	}
	r := containerRecipe(recipe.ContainerConfig{Image: "app:sha-abc", Resources: recipe.ContainerResources{MemoryMB: 256, MemorySwap: 512, CPUQuota: 50000}}, recipe.Health{})
	if err := validateRunShape(r); err != nil {
		t.Errorf("a complete set of limits was refused: %v", err)
	}
}

// TestAContainerGetsTheRecipeCommand: [lifecycle.run.exec] command and args
// used to reach processes only, so a container recipe could not change what
// its image runs.
func TestAContainerGetsTheRecipeCommand(t *testing.T) {
	r := containerRecipe(recipe.ContainerConfig{Image: "alpine:3"}, recipe.Health{})
	r.Lifecycle.Run.Exec.Command = "sleep"
	r.Lifecycle.Run.Exec.Args = []string{"300"}
	opts := buildRunnerOptions("app", r, "", nil)
	if opts.Command != "sleep" || len(opts.Args) != 1 || opts.Args[0] != "300" {
		t.Fatalf("container options carry command %q args %q", opts.Command, opts.Args)
	}
}

// TestValidateRunShapeRefusesExecFieldsAContainerIgnores: command and args
// reach a container, env and working_dir would not, and a container started
// without the environment it was given is the worse outcome. A process keeps
// all four.
func TestValidateRunShapeRefusesExecFieldsAContainerIgnores(t *testing.T) {
	env := containerRecipe(recipe.ContainerConfig{Image: "app:1"}, recipe.Health{})
	env.Lifecycle.Run.Exec.Env = map[string]string{"PORT": "8080"}
	if err := validateRunShape(env); err == nil || !strings.Contains(err.Error(), "container.env") {
		t.Errorf("exec.env on a container: err = %v, want a refusal naming container.env", err)
	}

	wd := containerRecipe(recipe.ContainerConfig{Image: "app:1"}, recipe.Health{})
	wd.Lifecycle.Run.Exec.WorkingDir = "/srv"
	if err := validateRunShape(wd); err == nil || !strings.Contains(err.Error(), "working_dir") {
		t.Errorf("exec.working_dir on a container: err = %v, want a refusal", err)
	}

	proc := &recipe.Recipe{}
	proc.Lifecycle.Run.Exec = recipe.LifecycleRunExec{Command: "app", Env: map[string]string{"PORT": "8080"}, WorkingDir: "/srv"}
	if err := validateRunShape(proc); err != nil {
		t.Errorf("a process with env and working_dir was refused: %v", err)
	}
}
