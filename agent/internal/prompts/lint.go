package prompts

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// BufferTable lists every array declared with a constant size in a C++ source,
// with the constant resolved through #define and const declarations where it
// can be. Only sizes that evaluate to a constant are listed. It is the
// mechanical half of a "limits" lint: the model reads the
// statement's maxima, this reads the program's capacities, and the comparison
// is one line of reasoning instead of a search through the source.
//
// Only declarations are matched (a type name before the identifier), so
// a[i] in an expression is not reported. Sizes that cannot be resolved are
// shown as written.
func BufferTable(source string) string {
	if strings.TrimSpace(source) == "" {
		return ""
	}
	consts := constants(source)
	type buf struct {
		name string
		dims []string
		line int
	}
	var bufs []buf
	seen := map[string]bool{}
	for i, ln := range strings.Split(source, "\n") {
		var found [][2]string // name, raw dims
		for _, loc := range declRe.FindAllStringSubmatchIndex(ln, -1) {
			found = append(found, [2]string{ln[loc[4]:loc[5]], ln[loc[6]:loc[7]]})
			// Further declarators of the same statement share the type:
			// "int a[N], b[M];" declares two buffers.
			rest := ln[loc[1]:]
			if k := strings.Index(rest, ";"); k >= 0 {
				rest = rest[:k]
			}
			for _, m := range moreRe.FindAllStringSubmatch(rest, -1) {
				found = append(found, [2]string{m[1], m[2]})
			}
		}
		for _, f := range found {
			name, raw := f[0], f[1]
			var dims []string
			resolved := true
			for _, d := range dimRe.FindAllStringSubmatch(raw, -1) {
				r, ok := resolve(strings.TrimSpace(d[1]), consts)
				resolved = resolved && ok
				dims = append(dims, r)
			}
			if len(dims) == 0 || !resolved {
				// A size that is not a compile-time constant is either an
				// expression (an index, not a declaration) or a VLA sized by
				// the input, and neither is a fixed capacity worth listing.
				continue
			}
			key := name + "[" + strings.Join(dims, "][") + "]"
			if seen[key] {
				continue
			}
			seen[key] = true
			bufs = append(bufs, buf{name: name, dims: dims, line: i + 1})
		}
	}
	if len(bufs) == 0 {
		return ""
	}
	sort.SliceStable(bufs, func(i, j int) bool { return bufs[i].line < bufs[j].line })
	var b strings.Builder
	for _, x := range bufs {
		fmt.Fprintf(&b, "- line %d: %s[%s]\n", x.line, x.name, strings.Join(x.dims, "]["))
	}
	return b.String()
}

var (
	// a type (possibly qualified, possibly with a template argument list of
	// simple words), an identifier, then one or more [..] groups. Reference
	// and pointer declarators are allowed before the name.
	declRe = regexp.MustCompile(`(?:^|[;{}(,]\s*)((?:static\s+|const\s+|unsigned\s+|signed\s+|long\s+)*(?:int|long|short|char|bool|float|double|size_t|int64_t|int32_t|uint64_t|uint32_t|ll|ull|string|bitset<[^>]*>|pair<[^>]*>|vector<[^>]*>|[A-Z]\w*|[a-z]\w*_t))\s+[*&]?\s*([A-Za-z_]\w*)\s*((?:\[[^\]]+\]\s*)+)`)
	dimRe  = regexp.MustCompile(`\[([^\]]+)\]`)
	moreRe = regexp.MustCompile(`,\s*[*&]?\s*([A-Za-z_]\w*)\s*((?:\[[^\]]+\]\s*)+)`)
	// #define NAME value, const int NAME = value, constexpr long NAME = value
	defineRe = regexp.MustCompile(`(?m)^\s*#\s*define\s+([A-Za-z_]\w*)\s+(.+?)\s*$`)
	constRe  = regexp.MustCompile(`\b(?:const|constexpr)\s+(?:static\s+)?(?:unsigned\s+|long\s+)*(?:int|long|size_t|ll|int64_t|auto)\s+([A-Za-z_]\w*)\s*=\s*([^;,]+)`)
)

// constants collects name -> expression from defines and const declarations.
func constants(source string) map[string]string {
	out := map[string]string{}
	for _, m := range defineRe.FindAllStringSubmatch(source, -1) {
		out[m[1]] = strings.TrimSpace(m[2])
	}
	for _, m := range constRe.FindAllStringSubmatch(source, -1) {
		out[m[1]] = strings.TrimSpace(m[2])
	}
	return out
}

// resolve evaluates a size expression made of integer literals, +, -, *, (),
// 1e5-style literals and names from consts, up to a small depth. Anything else
// is returned as written, with the resolved value appended when a name could
// be substituted but not fully evaluated.
func resolve(expr string, consts map[string]string) (string, bool) {
	sub := substitute(expr, consts, 0)
	if v, ok := evalInt(sub); ok {
		if sub != expr {
			return fmt.Sprintf("%s = %d", expr, v), true
		}
		return strconv.FormatInt(v, 10), true
	}
	return expr, false
}

func substitute(expr string, consts map[string]string, depth int) string {
	if depth > 4 {
		return expr
	}
	changed := false
	out := identRe.ReplaceAllStringFunc(expr, func(name string) string {
		if v, ok := consts[name]; ok {
			changed = true
			return "(" + v + ")"
		}
		return name
	})
	if changed {
		return substitute(out, consts, depth+1)
	}
	return out
}

var identRe = regexp.MustCompile(`[A-Za-z_]\w*`)

// evalInt is a tiny recursive-descent evaluator for + - * / ( ) over integer
// literals, including 1e5-style and ' digit separators.
func evalInt(s string) (int64, bool) {
	p := &parser{s: strings.ReplaceAll(strings.ReplaceAll(s, "'", ""), " ", "")}
	v, ok := p.expr()
	if !ok || p.i != len(p.s) {
		return 0, false
	}
	return v, true
}

type parser struct {
	s string
	i int
}

func (p *parser) peek() byte {
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func (p *parser) expr() (int64, bool) {
	v, ok := p.term()
	if !ok {
		return 0, false
	}
	for p.peek() == '+' || p.peek() == '-' {
		op := p.peek()
		p.i++
		w, ok := p.term()
		if !ok {
			return 0, false
		}
		if op == '+' {
			v += w
		} else {
			v -= w
		}
	}
	return v, true
}

func (p *parser) term() (int64, bool) {
	v, ok := p.factor()
	if !ok {
		return 0, false
	}
	for p.peek() == '*' || p.peek() == '/' {
		op := p.peek()
		p.i++
		w, ok := p.factor()
		if !ok || (op == '/' && w == 0) {
			return 0, false
		}
		if op == '*' {
			v *= w
		} else {
			v /= w
		}
	}
	return v, true
}

func (p *parser) factor() (int64, bool) {
	if p.peek() == '(' {
		p.i++
		v, ok := p.expr()
		if !ok || p.peek() != ')' {
			return 0, false
		}
		p.i++
		return v, true
	}
	j := p.i
	for j < len(p.s) && (p.s[j] >= '0' && p.s[j] <= '9' || p.s[j] == '.' || p.s[j] == 'e' || p.s[j] == 'E') {
		j++
	}
	if j == p.i {
		return 0, false
	}
	lit := p.s[p.i:j]
	p.i = j
	if strings.ContainsAny(lit, ".eE") {
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil || f != float64(int64(f)) {
			return 0, false
		}
		return int64(f), true
	}
	v, err := strconv.ParseInt(lit, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
