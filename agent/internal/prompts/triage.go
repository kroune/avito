package prompts

import (
	"fmt"
	"strings"

	"hackagent/internal/model"
)

// Triage is the model's one-shot diagnosis of a wrong solution. It is produced
// before any attack and recorded with every candidate, so that the final report
// can say why a strategy was chosen and not only that it worked.
type Triage struct {
	BugClass   string   `json:"bug_class"`  // one of the classes below
	Hypothesis string   `json:"hypothesis"` // one sentence naming the defect
	Strategies []string `json:"strategies"` // ordered strategy names from the catalog
	Confidence string   `json:"confidence"` // low | medium | high
}

// BugClasses is the closed vocabulary the triage step must use. It doubles as
// the taxonomy of the error analysis in the report.
var BugClasses = []string{
	"boundary",        // off-by-one, n=1, empty, k=0, last element
	"overflow",        // 32-bit accumulators, products, sums
	"logic",           // wrong formula, wrong branch, wrong tie-break
	"missing_case",    // a case of the statement is simply not handled
	"complexity",      // correct but too slow on maximal input
	"precision",       // float comparison, rounding
	"io_format",       // misreads input shape, wrong output shape
	"uninitialized",   // relies on a default that is not guaranteed
	"hardcoded_limit", // an array or loop bound smaller than the constraints
	"hash_collision",  // a hash with a small modulus or a single modulus; big random input finds the birthday
	"environment",     // relies on a runtime default the judge does not have (recursion limit, locale; the judge lifts the Python int/str digit limit)
	"unknown",
}

// TriagePrompt asks for a diagnosis in strict JSON. It is one request with no
// tools, which keeps the cost of the router flat across pairs.
func TriagePrompt(t model.Task, target model.Solution) []string {
	system := "You diagnose wrong solutions to competitive programming problems. Reply with one JSON object and nothing else."
	var b strings.Builder
	fmt.Fprintf(&b, "Problem %d: %s\n\n", t.ID, t.Title)
	b.WriteString("## Statement\n\n")
	b.WriteString(truncate(t.Statement, 12000))
	b.WriteString("\n\n## Author's correct solution\n\n")
	b.WriteString(fence(fenceLang(t.Correct.Lang), truncate(t.Correct.Source, 8000)))
	fmt.Fprintf(&b, "\n\n## Wrong solution %s (the one to break)\n\n", target.Name)
	b.WriteString(fence(fenceLang(target.Lang), truncate(target.Source, 12000)))
	if d := diagnosticsSection(target); d != "" {
		b.WriteString("\n\n" + d)
	}
	b.WriteString("\n\n## Task\n\n")
	b.WriteString("Compare the wrong solution with the correct one and name the defect. Then order the attack strategies by how likely each is to expose exactly that defect. Only a loop whose cost grows with the input size can be a complexity bug; a solution that is asymptotically the same as the author's cannot be timed out.\n\n")
	b.WriteString("Strategies (use these names only):\n")
	for _, s := range Strategies() {
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.WhenToUse)
	}
	b.WriteString("\nBug classes (use one): " + strings.Join(BugClasses, ", ") + "\n\n")
	b.WriteString("Compare what the correct solution does defensively with what the wrong one skips: a raised recursion limit, a 64-bit type, a second hash modulus. A missing sys.set_int_max_str_digits call is not a bug: the judge runs Python with PYTHONINTMAXSTRDIGITS=0, so numbers of any length parse. Something the author needed and the wrong solution lacks is the bug more often than any subtle formula. A hash modulo a number below 10^9 collides on a maximal random input; say so and ask for the largest random input the constraints allow.\n\n")
	b.WriteString("Reply with exactly this JSON shape:\n")
	b.WriteString(`{"bug_class":"...","hypothesis":"one sentence","strategies":["name1","name2","name3"],"confidence":"low|medium|high"}`)
	return []string{system, b.String()}
}
