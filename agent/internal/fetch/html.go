package fetch

import (
	"html"
	"strings"
)

// The standard library ships no HTML parser, and the contest pages are simple,
// well-formed and stable, so a tolerant hand-written scanner is enough: find the
// region of interest by string search, then walk it tag by tag.
//
// Everything here is deliberately forgiving: unknown tags are dropped, an
// unterminated tag ends the fragment, and nothing panics on malformed input.

// blockTags are the elements whose boundaries become line breaks in textify.
var blockTags = map[string]bool{
	"p": true, "div": true, "li": true, "ul": true, "ol": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"br": true, "pre": true, "tr": true, "td": true, "th": true, "table": true,
	"section": true, "article": true, "blockquote": true, "dt": true, "dd": true,
	"hr": true,
}

// textify renders an HTML fragment as plain text.
//
// Tags are dropped, entities decoded, block boundaries become line breaks and
// runs of flat whitespace collapse to one space, so the result reads like the
// rendered page. Whitespace inside <pre> is preserved verbatim, which keeps
// sample payloads and inline code intact. LaTeX such as $K_1$ is plain text on
// these pages and passes through untouched; any rendered span nesting is simply
// stripped to its text.
func textify(fragment string) string {
	var b strings.Builder
	inPre := 0
	for i := 0; i < len(fragment); {
		rel := strings.IndexByte(fragment[i:], '<')
		if rel < 0 {
			writeText(&b, fragment[i:], inPre > 0)
			break
		}
		if rel > 0 {
			writeText(&b, fragment[i:i+rel], inPre > 0)
		}
		j := i + rel
		if strings.HasPrefix(fragment[j:], "<!--") {
			end := strings.Index(fragment[j:], "-->")
			if end < 0 {
				break
			}
			i = j + end + 3
			continue
		}
		gt := strings.IndexByte(fragment[j:], '>')
		if gt < 0 {
			break
		}
		name, closing := parseTagName(fragment[j+1 : j+gt])
		i = j + gt + 1

		if !closing && (name == "script" || name == "style") {
			// Skip the element body: it is never statement text.
			rest := strings.ToLower(fragment[i:])
			end := strings.Index(rest, "</"+name)
			if end < 0 {
				break
			}
			gt2 := strings.IndexByte(fragment[i+end:], '>')
			if gt2 < 0 {
				break
			}
			i += end + gt2 + 1
			continue
		}
		if name == "pre" {
			if closing {
				inPre--
				if inPre < 0 {
					inPre = 0
				}
			} else {
				inPre++
			}
		}
		if blockTags[name] {
			writeBreak(&b)
		}
	}
	return normalizeLines(b.String())
}

// writeText appends text with entities decoded; outside <pre> all whitespace
// runs become a single space.
func writeText(b *strings.Builder, s string, raw bool) {
	s = html.UnescapeString(s)
	if raw {
		b.WriteString(s)
		return
	}
	var lastSpace bool
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
}

// writeBreak starts a new line unless the buffer already ends with one.
func writeBreak(b *strings.Builder) {
	s := b.String()
	if s == "" || strings.HasSuffix(s, "\n") {
		return
	}
	b.WriteByte('\n')
}

// normalizeLines trims trailing spaces, drops leading and trailing blank lines
// and squeezes runs of blank lines into a single separator.
func normalizeLines(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t\r")
		if strings.TrimSpace(ln) == "" {
			blank++
			continue
		}
		if blank > 0 && len(out) > 0 {
			out = append(out, "")
		}
		blank = 0
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

// stripTags removes markup but keeps text verbatim, newlines included. It is
// used for the contents of <pre> blocks, where layout matters.
func stripTags(fragment string) string {
	var b strings.Builder
	for i := 0; i < len(fragment); {
		rel := strings.IndexByte(fragment[i:], '<')
		if rel < 0 {
			b.WriteString(html.UnescapeString(fragment[i:]))
			break
		}
		b.WriteString(html.UnescapeString(fragment[i : i+rel]))
		j := i + rel
		if strings.HasPrefix(fragment[j:], "<!--") {
			end := strings.Index(fragment[j:], "-->")
			if end < 0 {
				break
			}
			i = j + end + 3
			continue
		}
		gt := strings.IndexByte(fragment[j:], '>')
		if gt < 0 {
			break
		}
		i = j + gt + 1
	}
	return b.String()
}

// parseTagName extracts the element name of a tag body like `p class="x"` or
// `/p` and reports whether it is a closing tag.
func parseTagName(tag string) (name string, closing bool) {
	tag = strings.TrimSpace(tag)
	if strings.HasPrefix(tag, "/") {
		closing = true
		tag = tag[1:]
	}
	end := len(tag)
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '/' || c == '>' || c == '"' || c == '=' {
			end = i
			break
		}
	}
	return strings.ToLower(tag[:end]), closing
}

// trimOneNewline drops exactly one trailing line break. Sample payloads on the
// page end with the newline that precedes </code>, which is not part of the
// data, but any further blank lines are kept verbatim.
func trimOneNewline(s string) string {
	s = strings.TrimSuffix(s, "\n")
	return strings.TrimSuffix(s, "\r")
}

// indexFold is strings.Index with ASCII case folding; the pages are consistent
// but the tag scan should not depend on that.
func indexFold(s, substr string) int {
	if len(substr) == 0 {
		return 0
	}
	lower := strings.ToLower(s)
	sub := strings.ToLower(substr)
	return strings.Index(lower, sub)
}

// sliceFrom returns the part of doc after the first occurrence of marker (after
// the closing '>' of its opening tag) and its offset, or false when absent.
func sliceFrom(doc, marker string) (string, int, bool) {
	i := strings.Index(doc, marker)
	if i < 0 {
		return "", 0, false
	}
	gt := strings.IndexByte(doc[i:], '>')
	if gt < 0 {
		return "", 0, false
	}
	start := i + gt + 1
	return doc[start:], start, true
}

// cutTo returns the part of doc before the first occurrence of marker.
func cutTo(doc, marker string) (string, bool) {
	i := strings.Index(doc, marker)
	if i < 0 {
		return doc, false
	}
	return doc[:i], true
}
