package runner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestContainerCmdReplacesTheImageCMD: what a recipe's exec block becomes for
// a container, as `docker run IMAGE ...` reads it.
func TestContainerCmdReplacesTheImageCMD(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		want []string
	}{
		{"nothing declared keeps the image's CMD", Options{}, nil},
		{"a command and its args", Options{Command: "sleep", Args: []string{"300"}}, []string{"sleep", "300"}},
		{"args alone, for an image with an ENTRYPOINT", Options{Args: []string{"--port", "8080"}}, []string{"--port", "8080"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ContainerCmd(tc.opts); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ContainerCmd = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCLIStartPutsTheCommandAfterTheImage drives Start against a fake CLI that
// records its arguments: the command must follow the image, where it replaces
// the CMD and keeps the ENTRYPOINT.
func TestCLIStartPutsTheCommandAfterTheImage(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	cli := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\ncase \"$1\" in run) echo 0123456789abcdef ;; wait) sleep 5 ;; esac\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &CLIRunner{cli: cli}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := r.Start(ctx, Options{Name: "app", Image: "alpine:3", Command: "sleep", Args: []string{"300"}}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	b, _ := os.ReadFile(calls)
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "run ") {
			if !strings.HasSuffix(line, " alpine:3 sleep 300") {
				t.Errorf("run line = %q, want it to end in the image and then the command", line)
			}
			return
		}
	}
	t.Fatalf("no run call recorded:\n%s", b)
}
