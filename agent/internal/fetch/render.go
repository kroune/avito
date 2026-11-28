package fetch

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"hackagent/internal/model"
)

// renderStatement builds the Markdown statement that is written to
// statement.md and mirrored into the manifest, so both always agree.
//
// The samples are appended as fenced blocks: the section text itself never
// contains them, because the page keeps input and output payloads in separate
// <pre> blocks that are parsed structurally rather than as prose.
func renderStatement(t model.Task, p problemPage) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# %s\n", t.Title)

	if line := limitsLine(t.Limits); line != "" {
		fmt.Fprintf(&b, "\n%s\n", line)
	}

	writeSection(&b, "Описание задачи", p.Desc)
	for _, s := range []struct{ heading, body string }{
		{"Формат ввода", p.Input},
		{"Формат вывода", p.Output},
		{"Примечания", p.Notes},
	} {
		writeSection(&b, s.heading, s.body)
	}

	if len(t.Samples) > 0 {
		b.WriteString("\n## Примеры\n")
		for i, s := range t.Samples {
			fmt.Fprintf(&b, "\n### Пример %d\n", i+1)
			writePayload(&b, "Ввод", s.Input)
			writePayload(&b, "Вывод", s.Output)
		}
	}
	return b.String()
}

func writeSection(b *strings.Builder, heading, body string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return
	}
	fmt.Fprintf(b, "\n## %s\n\n%s\n", heading, body)
}

func writePayload(b *strings.Builder, label, payload string) {
	fence := fenceFor(payload)
	fmt.Fprintf(b, "\n%s:\n\n%s\n%s\n%s\n", label, fence+"text", payload, fence)
}

// fenceFor picks a backtick run longer than any inside the payload.
func fenceFor(payload string) string {
	longest, run := 0, 0
	for i := 0; i < len(payload); i++ {
		if payload[i] == '`' {
			run++
			if run > longest {
				longest = run
			}
			continue
		}
		run = 0
	}
	n := 3
	if longest >= n {
		n = longest + 1
	}
	return strings.Repeat("`", n)
}

// limitsLine renders the resource limits as one readable line.
func limitsLine(l model.Limits) string {
	var parts []string
	if l.TimeMS > 0 {
		parts = append(parts, "время — "+strconv.Itoa(l.TimeMS)+" мс")
	}
	if l.TLMS > 0 {
		parts = append(parts, "порог TL — "+strconv.Itoa(l.TLMS)+" мс")
	}
	if l.MemoryMB > 0 {
		parts = append(parts, "память — "+strconv.Itoa(l.MemoryMB)+" МиБ")
	}
	if l.MaxInputB > 0 {
		parts = append(parts, "размер входа — до "+strconv.Itoa(l.MaxInputB)+" байт")
	}
	if len(parts) == 0 {
		return ""
	}
	return "Ограничения: " + strings.Join(parts, ", ") + "."
}

// writeSamples stores the sample pairs on their own, for the runner to feed to
// the solutions without parsing Markdown.
func writeSamples(path string, samples []model.Sample) error {
	list := make([]manifestSample, 0, len(samples))
	for _, s := range samples {
		list = append(list, manifestSample{Input: s.Input, Output: s.Output})
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return fmt.Errorf("encode samples: %w", err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
