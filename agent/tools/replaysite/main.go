// Command replaysite replays the downloaded site submissions (with their real
// verdicts) through the local judge and prints the agreement matrix. It is the
// calibration of the local judge: every disagreement is either a stale limit,
// a validator gap, or a hardware difference, and each one is worth a look.
//
//	go run ./tools/replaysite -meta /tmp/site-replay/meta.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"hackagent/internal/checker"
	"hackagent/internal/fetch"
	"hackagent/internal/judge"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/spec"
	"hackagent/internal/validator"
)

type entry struct {
	File    string `json:"file"`
	Name    string `json:"name"`
	Verdict string `json:"verdict"`
	Inp     string `json:"inp"`
	Sol     string `json:"sol"`
	Time    string `json:"time"`
}

func main() {
	dir := flag.String("dir", "data", "data directory")
	meta := flag.String("meta", "", "meta.json produced from the site submission index")
	jsonl := flag.String("jsonl", "", "write one record per file for calibration")
	flag.Parse()
	if *meta == "" {
		log.Fatal("-meta is required")
	}
	raw, err := os.ReadFile(*meta)
	if err != nil {
		log.Fatal(err)
	}
	var entries []entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		log.Fatal(err)
	}
	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		log.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(*dir, "answer-modes.json")); err == nil {
		modes := map[int]string{}
		if json.Unmarshal(raw, &modes) == nil {
			for i := range tasks {
				if m, ok := modes[tasks[i].ID]; ok {
					tasks[i].AnswerMode = model.AnswerMode(m)
				}
			}
		}
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	local.TimingSem = make(chan struct{}, 1)
	os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755)
	specs := &spec.Synth{Runner: local, Dir: filepath.Join(*dir, "specs")}
	plain := &validator.Synth{Runner: local, Dir: filepath.Join(*dir, "validators")}
	checkers := &checker.Synth{Runner: local, Dir: filepath.Join(*dir, "checkers")}
	j := &judge.Judge{
		Tasks:  tasks,
		Runner: local,
		ValidatorFor: func(t model.Task) string {
			if p := specs.Cached(t); p != "" {
				return p
			}
			return plain.Cached(t)
		},
		Validate: func(ctx context.Context, path, input string) (bool, string, error) {
			if filepath.Dir(path) == filepath.Clean(specs.Dir) {
				return spec.Validate(ctx, path, input)
			}
			return validator.Run(ctx, path, input)
		},
		CheckerFor: checkers.Cached,
	}

	ctx := context.Background()
	var recs *os.File
	if *jsonl != "" {
		recs, err = os.Create(*jsonl)
		if err != nil {
			log.Fatal(err)
		}
		defer recs.Close()
	}
	agree := 0
	cells := map[string]int{}
	var mism []string
	for _, e := range entries {
		raw, err := os.ReadFile(e.File)
		if err != nil {
			log.Fatal(err)
		}
		got := j.File(ctx, e.Name, raw)
		real := shortVerdict(e.Verdict)
		mine := shortVerdict(got.Verdict)
		cells[real+" -> "+mine]++
		if recs != nil {
			rec, _ := json.Marshal(map[string]any{"sol": e.Sol, "inp": e.Inp, "real": real, "local": mine,
				"cpu_ms": got.CPUMs, "limit_ms": got.LimitMS, "lang": got.Lang, "detail": got.Detail})
			fmt.Fprintln(recs, string(rec))
		}
		if real == mine {
			agree++
			continue
		}
		mism = append(mism, fmt.Sprintf("%-5s inp=%s real=%-10s local=%-10s %s | %s",
			e.Sol, e.Inp, real, mine, e.Time, strings.TrimSpace(got.Detail)))
	}
	fmt.Printf("agreement: %d/%d\n\nmatrix (real -> local):\n", agree, len(entries))
	keys := make([]string, 0, len(cells))
	for k := range cells {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %-24s %d\n", k, cells[k])
	}
	fmt.Println("\nmismatches:")
	sort.Strings(mism)
	for _, m := range mism {
		fmt.Println("  " + m)
	}
}

func shortVerdict(v string) string {
	switch {
	case strings.HasPrefix(v, "Удачный"):
		return "HACK"
	case strings.HasPrefix(v, "Неудачный"):
		return "NOHACK"
	default:
		return "INVALID"
	}
}
