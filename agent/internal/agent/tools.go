package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Workspace is a scratch directory the model is allowed to touch. Every path the
// model produces is resolved inside it, so a stray "../../" cannot escape.
type Workspace struct {
	Root     string
	MaxRead  int
	BashWall time.Duration
}

// NewWorkspace prepares the directory.
func NewWorkspace(root string) (*Workspace, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &Workspace{Root: abs, MaxRead: 64 << 10, BashWall: 120 * time.Second}, nil
}

// Resolve maps a model-supplied path to an absolute path inside the workspace.
func (w *Workspace) Resolve(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	if filepath.IsAbs(p) {
		p = strings.TrimPrefix(p, "/")
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == string(filepath.Separator) {
		return "", fmt.Errorf("path %q does not name a file", p)
	}
	if strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("path %q escapes the workspace", p)
	}
	return filepath.Join(w.Root, clean), nil
}

// Tools returns the standard tool set for this workspace.
func (w *Workspace) Tools() []Tool {
	return []Tool{
		{
			Name: "write",
			Desc: "Write a file in the workspace. args: path, content",
			Run: func(_ context.Context, args map[string]any) (string, error) {
				path, err := w.Resolve(str(args["path"]))
				if err != nil {
					return "", err
				}
				content := str(args["content"])
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return "", err
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					return "", err
				}
				return fmt.Sprintf("wrote %d bytes to %s", len(content), filepath.Base(path)), nil
			},
		},
		{
			Name: "read",
			Desc: "Read a file from the workspace. args: path",
			Run: func(_ context.Context, args map[string]any) (string, error) {
				path, err := w.Resolve(str(args["path"]))
				if err != nil {
					return "", err
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					return "", err
				}
				if len(raw) > w.MaxRead {
					raw = raw[:w.MaxRead]
					return string(raw) + "\n…truncated", nil
				}
				return string(raw), nil
			},
		},
		{
			Name: "bash",
			Desc: "Run a shell command inside the workspace. args: cmd",
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				cmdStr := str(args["cmd"])
				if strings.TrimSpace(cmdStr) == "" {
					return "", fmt.Errorf("empty cmd")
				}
				wall := w.BashWall
				if wall <= 0 {
					wall = 120 * time.Second
				}
				cctx, cancel := context.WithTimeout(ctx, wall)
				defer cancel()
				cmd := exec.CommandContext(cctx, "bash", "-lc", cmdStr)
				IsolateProcess(cmd)
				cmd.Dir = w.Root
				// The judge's Python environment, mirrored from runner.PythonEnv
				// (this package cannot import runner), plus unbuffered output so a
				// probe cut off by the wall clock still shows what it printed.
				cmd.Env = append(os.Environ(), "PYTHONINTMAXSTRDIGITS=0", "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1", "PYTHONHASHSEED=0", "PYTHONUNBUFFERED=1")
				// The model types python3; make it the same interpreter the
				// verifier uses, or what it observes in bash and what the gate
				// measures would disagree.
				if py := os.Getenv("HACK_PYTHON"); py != "" {
					cmd.Env = append(cmd.Env, "PATH="+pythonFirstPath(py))
				}
				var out limited
				out.limit = 32 << 10
				cmd.Stdout = &out
				cmd.Stderr = &out
				err := cmd.Run()
				code := 0
				if cmd.ProcessState != nil {
					code = cmd.ProcessState.ExitCode()
				}
				text := out.String()
				if err != nil && cctx.Err() == context.DeadlineExceeded {
					return fmt.Sprintf("exit=%d timeout after %s\n%s", code, wall, text), nil
				}
				if err != nil && code == 0 {
					return fmt.Sprintf("error: %v\n%s", err, text), nil
				}
				return fmt.Sprintf("exit=%d\n%s", code, text), nil
			},
		},
	}
}

type limited struct {
	buf   bytes.Buffer
	limit int
}

func (l *limited) Write(p []byte) (int, error) {
	room := l.limit - l.buf.Len()
	if room <= 0 {
		return len(p), nil
	}
	if len(p) > room {
		l.buf.Write(p[:room])
		return len(p), nil
	}
	l.buf.Write(p)
	return len(p), nil
}

func (l *limited) String() string { return l.buf.String() }

// pythonFirstPath returns PATH with a shim directory in front where python3
// points at py. The directory is created once per process under the temp dir.
func pythonFirstPath(py string) string {
	shimOnce.Do(func() {
		dir, err := os.MkdirTemp("", "hack-python-shim-")
		if err != nil {
			return
		}
		link := filepath.Join(dir, "python3")
		if err := os.Symlink(py, link); err != nil {
			return
		}
		shimDir = dir
	})
	if shimDir == "" {
		return os.Getenv("PATH")
	}
	return shimDir + string(os.PathListSeparator) + os.Getenv("PATH")
}

var (
	shimOnce sync.Once
	shimDir  string
)
