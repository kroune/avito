package runner

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Environment records the local toolchain that produced an experiment's
// verdicts. It is written before a run so results can be compared on the same
// interpreter, compiler and compilation settings.
type Environment struct {
	CapturedAt      time.Time `json:"captured_at"`
	OS              string    `json:"os"`
	Arch            string    `json:"arch"`
	GoVersion       string    `json:"go_version"`
	PythonPath      string    `json:"python_path"`
	PythonVersion   string    `json:"python_version"`
	CompilerPath    string    `json:"compiler_path"`
	CompilerVersion string    `json:"compiler_version"`
	CompileFlags    []string  `json:"compile_flags"`
}

func InspectEnvironment(ctx context.Context) (Environment, error) {
	env := Environment{
		CapturedAt:   time.Now().UTC(),
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		GoVersion:    runtime.Version(),
		PythonPath:   PythonPath(),
		CompilerPath: CXX(),
		CompileFlags: CompileFlags("<output>", "<source>"),
	}
	var err error
	if env.PythonVersion, err = toolVersion(ctx, env.PythonPath); err != nil {
		return Environment{}, fmt.Errorf("Python %q: %w", env.PythonPath, err)
	}
	if env.CompilerVersion, err = toolVersion(ctx, env.CompilerPath); err != nil {
		return Environment{}, fmt.Errorf("C++ compiler %q: %w", env.CompilerPath, err)
	}
	return env, nil
}

func toolVersion(ctx context.Context, tool string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, tool, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("--version: %w: %s", err, strings.TrimSpace(string(out)))
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", fmt.Errorf("--version returned no output")
	}
	if i := strings.IndexByte(version, '\n'); i >= 0 {
		version = version[:i]
	}
	return version, nil
}
