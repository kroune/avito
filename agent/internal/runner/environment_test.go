package runner

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestInspectEnvironment(t *testing.T) {
	if _, err := exec.LookPath(PythonPath()); err != nil {
		t.Skip("Python is not installed")
	}
	if _, err := exec.LookPath("g++"); err != nil {
		t.Skip("g++ is not installed")
	}
	env, err := InspectEnvironment(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if env.OS == "" || env.Arch == "" || env.GoVersion == "" {
		t.Fatalf("platform fields are incomplete: %+v", env)
	}
	if !strings.Contains(strings.ToLower(env.PythonVersion), "python") {
		t.Fatalf("unexpected Python version %q", env.PythonVersion)
	}
	if env.CompilerVersion == "" || len(env.CompileFlags) == 0 {
		t.Fatalf("C++ environment is incomplete: %+v", env)
	}
}
