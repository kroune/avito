package spec

import (
	"fmt"
	"regexp"
	"strings"
)

// Promises are the statement sentences that state a constraint the input
// format alone does not express: distinctness, non-intersection, sortedness,
// connectivity, a bound on a sum, "it is guaranteed that". A writer that
// reads only the format block misses them, and the judge's validator does
// not: in the final stage a spec for "блоки не пересекаются" accepted
// intersecting blocks, and every input the fuzzer produced was INVALID_TEST.
//
// The harness numbers these sentences in the prompt and the floor requires
// each number to appear in spec.cpp, either in an ensure reason or in an
// explicit "// P3: implied by ..." comment, so coverage is a mechanical
// check rather than a hope.

// promiseLexicon lists stems (lower-cased, Russian and English) whose
// presence marks a sentence as a promise. Each stem is matched as a
// substring, so "гарантир" covers "гарантируется" and "гарантировано".
var promiseLexicon = []string{
	"гарантир", "различн", "не совпада", "не пересека", "не повторя", "уникальн",
	"попарно", "отсортирован", "неубыва", "невозраста", "возрастан", "убыван", "упорядоч",
	"связн", "дерев", "перестановк", "сумма", "суммарн", "в сумме", "не более", "не превосход", "не превыша",
	"хотя бы", "по крайней мере", "ровно", "не менее",
	"guarantee", "distinct", "pairwise", "unique", "no two", "sorted", "non-decreasing", "nondecreasing",
	"increasing", "decreasing", "connected", "tree", "permutation", "sum of", "total", "at most", "at least", "exactly",
	"does not exceed", "do not exceed", "not exceed", "intersect", "overlap",
}

var sentenceSplit = regexp.MustCompile(`(?s)[^.!?\n]+[.!?]?`)

// Promises extracts the numbered promise sentences from a statement. Only
// the description and input sections count: output-format sentences talk
// about the answer, and samples are not prose.
func Promises(statement string) []string {
	text := statement
	if i := strings.Index(text, "## Формат вывода"); i >= 0 {
		text = text[:i]
	} else if i := strings.Index(text, "## Output"); i >= 0 {
		text = text[:i]
	}
	description, input := text, ""
	for _, h := range []string{"## Формат ввода", "## Input"} {
		if i := strings.Index(text, h); i >= 0 {
			description, input = text[:i], text[i:]
			break
		}
	}
	// The input section is where constraints live: every lexicon stem
	// counts. The description is narrative ("две различные частоты", "дерево
	// поиска"), so only the stems that name a promise outright count there.
	var out []string
	seen := map[string]bool{}
	collect := func(text string, lexicon []string) {
		for _, s := range sentences(text) {
			if seen[s] {
				continue
			}
			low := strings.ToLower(s)
			for _, stem := range lexicon {
				if strings.Contains(low, stem) {
					out = append(out, s)
					seen[s] = true
					break
				}
			}
		}
	}
	collect(description, strictLexicon)
	collect(input, promiseLexicon)
	return out
}

// strictLexicon marks a promise anywhere, including narrative prose.
var strictLexicon = []string{
	"гарантир", "различн", "не совпада", "не пересека", "не повторя", "попарно", "уникальн",
	"guarantee", "distinct", "pairwise", "no two", "intersect", "overlap", "unique",
}

// sentences splits prose into trimmed sentences, skipping headings and
// fenced blocks.
func sentences(text string) []string {
	var lines []string
	fenced := false
	for _, ln := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "```") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(trimmed, "#") {
			continue
		}
		lines = append(lines, ln)
	}
	var out []string
	for _, s := range sentenceSplit.FindAllString(strings.Join(lines, "\n"), -1) {
		s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
		if len(s) >= 12 && !strings.HasSuffix(s, ":") {
			out = append(out, s)
		}
	}
	return out
}

// promiseTag is how promise k is referenced in spec.cpp.
func promiseTag(k int) string { return fmt.Sprintf("P%d", k+1) }

// PromiseSection renders the numbered promises for the writer's prompt.
func PromiseSection(promises []string) string {
	if len(promises) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Promises to cover\n\n")
	b.WriteString("These statement sentences state constraints beyond token ranges. For each one, spec.cpp must either check it with io.ensure whose reason starts with its tag (io.ensure(cond, \"P2: blocks do not intersect\")) or carry a comment `// P2: implied by ...` naming the call that already enforces it (a bound passed to io.integer, io.tree's connectivity check) or saying why it is not a constraint on the input. The floor rejects a spec that mentions a tag nowhere. Think about what the judge's validator checks: it rejects every input that breaks one of these, and a rejected input is a wasted submission.\n\n")
	for i, p := range promises {
		fmt.Fprintf(&b, "- %s: %s\n", promiseTag(i), p)
	}
	b.WriteString("\n")
	return b.String()
}

// MissingPromises returns the tags that spec source does not mention.
func MissingPromises(source string, promises []string) []string {
	var missing []string
	for i := range promises {
		tag := promiseTag(i)
		if !strings.Contains(source, "\""+tag+":") && !strings.Contains(source, "\""+tag+" ") &&
			!strings.Contains(source, "// "+tag+":") && !strings.Contains(source, "//"+tag+":") && !strings.Contains(source, "// "+tag+" ") {
			missing = append(missing, tag)
		}
	}
	return missing
}
