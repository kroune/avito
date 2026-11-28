package pipeline

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

func TestLaunchersRunBothLanguages(t *testing.T) {
	dir := t.TempDir()
	ws, _ := agent.NewWorkspace(dir)
	task := model.Task{
		ID:      1,
		Correct: model.Solution{Name: "c", Lang: "cpp", Source: "#include <iostream>\nint main(){int a;std::cin>>a;std::cout<<a*2;}\n"},
		Samples: []model.Sample{{Input: "21", Output: "42"}},
	}
	target := model.Solution{Name: "w", Lang: "py", Source: "print(int(input())*3)\n"}
	if err := seedWorkspace(task, target, ws); err != nil {
		t.Fatal(err)
	}
	run := func(script string) string {
		cmd := exec.Command("sh", "-c", "./"+script+" < samples/1.in")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Skipf("%s failed (no g++?): %v %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := run("correct.sh"); got != "42" {
		t.Fatalf("correct.sh printed %q", got)
	}
	if got := run("target.sh"); got != "63" {
		t.Fatalf("target.sh printed %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "correct.bin")); err != nil {
		t.Fatal("compiled binary was not cached")
	}
	if got := harvestArtifact(dir, "generator"); got != "" {
		t.Fatalf("seeded files must never be harvested, got %q", got)
	}
}
