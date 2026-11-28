package fetch

import (
	"fmt"
	"strconv"
	"strings"

	"hackagent/internal/model"
)

// problemPage is everything one /tasks/<id> page yields before any material is
// downloaded.
type problemPage struct {
	Title     string
	Limits    model.Limits
	MaxInputB int
	Desc      string // description, without the samples
	Input     string // "Формат ввода"
	Output    string // "Формат вывода"
	Notes     string // everything else after the output section, if any
	Samples   []model.Sample
	Correct   materialLink
	Wrong     []materialLink
}

// materialLink is one sidebar link to a raw solution file.
type materialLink struct {
	Path string // "/materials/1"
	File string // link text without the download arrow: "1-correct.py"
}

// parseProblem extracts the statement, the limits and the sidebar links.
func parseProblem(doc string) (problemPage, error) {
	var p problemPage

	// The statement lives between the .statement div and the sidebar. Slicing
	// there is what keeps the sidebar text ("Верное решение", "Решения для
	// взлома") out of the statement.
	stmt, stmtStart, ok := sliceFrom(doc, `class="statement"`)
	if !ok {
		return p, fmt.Errorf("statement block not found")
	}
	if body, found := cutTo(stmt, `<aside class="problem-sidebar"`); found {
		stmt = body
	} else if body, found := cutTo(stmt, "</article>"); found {
		stmt = body
	}
	head := doc[:stmtStart]

	p.Title = lastHeadingText(head, "h1")

	limitsHTML := head
	if block, found := cutToFrom(head, `class="problem-limits"`, "</div>"); found {
		limitsHTML = block
	}
	p.Limits = parseLimits(limitsHTML)

	p.Desc, p.Input, p.Output, p.Notes, p.Samples = parseStatement(stmt)
	p.MaxInputB = parseMaxInputB(strings.Join([]string{p.Desc, p.Input, p.Output, p.Notes}, "\n"))

	side, _, ok := sliceFrom(doc[stmtStart:], `class="problem-sidebar"`)
	if !ok {
		return p, fmt.Errorf("sidebar not found")
	}
	p.Correct, p.Wrong = parseSidebar(side)
	if p.Correct.Path == "" {
		return p, fmt.Errorf("correct solution link not found")
	}
	if len(p.Wrong) == 0 {
		return p, fmt.Errorf("no wrong solution links found")
	}
	return p, nil
}

// parseStatement splits the statement body into its sections and samples.
//
// The description is either under an "Описание задачи" heading or, on most of
// these pages, is simply the text before the first heading; both shapes occur,
// so the preamble is always part of the description.
func parseStatement(stmt string) (desc, in, out, notes string, samples []model.Sample) {
	preamble, chunks := splitChunks(stmt)

	var d, i, o, n strings.Builder
	d.WriteString(textify(preamble))
	section := "desc"
	sawSections := false
	sampleStart, sampleEnd := -1, len(stmt)
	for _, ch := range chunks {
		kind := classifyHeading(ch.heading)
		if kind == "samples" {
			if sampleStart < 0 {
				sampleStart = ch.start
			}
			continue
		}
		if sampleStart >= 0 && sampleEnd == len(stmt) {
			// The samples end where the next real section begins; problem 5
			// puts "Примечания" after them.
			sampleEnd = ch.start
		}
		body := textify(ch.body)
		if body != "" {
			sawSections = true
		}
		switch kind {
		case "desc":
			section = "desc"
			join(&d, body)
		case "input":
			section = "input"
			i.WriteString(body)
		case "output":
			section = "output"
			o.WriteString(body)
		case "notes":
			section = "notes"
			join(&n, body)
		default:
			// An unrecognised heading between the description and the input
			// format still belongs to the description; anything after the
			// output format is a note.
			body = headingLine(ch.heading, body)
			if section == "desc" {
				join(&d, body)
			} else {
				join(&n, body)
			}
		}
	}
	if !sawSections && d.Len() == 0 {
		// A page with no section headings at all: everything before the first
		// payload block is the description.
		head, _ := cutTo(stmt, "<pre")
		d.WriteString(textify(head))
	}
	sampleRegion := ""
	if sampleStart >= 0 {
		if sampleEnd > sampleStart && sampleEnd <= len(stmt) {
			sampleRegion = stmt[sampleStart:sampleEnd]
		} else {
			sampleRegion = stmt[sampleStart:]
		}
	}
	return d.String(), i.String(), o.String(), n.String(), parseSamples(sampleRegion)
}

func join(b *strings.Builder, text string) {
	if text == "" {
		return
	}
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString(text)
}

func headingLine(heading, body string) string {
	if body == "" {
		return heading
	}
	return heading + "\n\n" + body
}

// chunk is a heading plus the markup that follows it, up to the next heading.
type chunk struct {
	heading string
	body    string
	start   int // offset of the opening heading tag
}

// splitChunks walks the h2/h3 headings of a fragment. It returns the markup
// before the first heading and the chunks in document order.
func splitChunks(fragment string) (preamble string, chunks []chunk) {
	type found struct {
		pos  int
		name string
	}
	var heads []found
	for i := 0; i < len(fragment); {
		pos, name := -1, ""
		for _, h := range []string{"<h2", "<h3"} {
			if p := indexFold(fragment[i:], h); p >= 0 && (pos < 0 || i+p < pos) {
				pos, name = i+p, h[1:]
			}
		}
		if pos < 0 {
			break
		}
		heads = append(heads, found{pos: pos, name: name})
		i = pos + 3
	}
	if len(heads) == 0 {
		return fragment, nil
	}
	preamble = fragment[:heads[0].pos]
	for k, h := range heads {
		openGT := strings.IndexByte(fragment[h.pos:], '>')
		if openGT < 0 {
			break
		}
		bodyStart := h.pos + openGT + 1
		closeAt := indexFold(fragment[bodyStart:], "</"+h.name)
		if closeAt < 0 {
			break
		}
		closeAt += bodyStart
		heading := textify(fragment[bodyStart:closeAt])
		nextGT := strings.IndexByte(fragment[closeAt:], '>')
		if nextGT < 0 {
			break
		}
		bodyStart = closeAt + nextGT + 1
		bodyEnd := len(fragment)
		if k+1 < len(heads) {
			bodyEnd = heads[k+1].pos
		}
		if bodyEnd < bodyStart {
			bodyEnd = bodyStart
		}
		chunks = append(chunks, chunk{
			heading: heading,
			body:    fragment[bodyStart:bodyEnd],
			start:   h.pos,
		})
	}
	return preamble, chunks
}

// classifyHeading maps a Russian section heading to a section kind.
func classifyHeading(heading string) string {
	h := strings.ToLower(strings.TrimSpace(heading))
	switch {
	case strings.Contains(h, "примечан"):
		return "notes"
	case strings.Contains(h, "пример"):
		return "samples"
	case strings.Contains(h, "описан") || strings.Contains(h, "условие") || strings.Contains(h, "легенда"):
		return "desc"
	case strings.Contains(h, "формат ввода"), strings.Contains(h, "входные данные"), strings.HasSuffix(h, "ввод"):
		return "input"
	case strings.Contains(h, "формат вывода"), strings.Contains(h, "выходные данные"), strings.HasSuffix(h, "вывод"):
		return "output"
	}
	return ""
}

// parseSamples pairs every input with the output that follows it in the samples
// region. Each payload sits in a <pre> block labelled "Ввод"/"Входные данные" or
// "Вывод"/"Выходные данные".
func parseSamples(region string) []model.Sample {
	if region == "" {
		return nil
	}
	type block struct {
		text  string
		label string
	}
	var blocks []block
	prevEnd := 0
	for i := 0; i < len(region); {
		rel := indexFold(region[i:], "<pre")
		if rel < 0 {
			break
		}
		start := i + rel
		gt := strings.IndexByte(region[start:], '>')
		if gt < 0 {
			break
		}
		body := start + gt + 1
		end := indexFold(region[body:], "</pre>")
		if end < 0 {
			break
		}
		text := trimOneNewline(stripTags(region[body : body+end]))
		blocks = append(blocks, block{text: text, label: labelBefore(region, prevEnd, start)})
		prevEnd = body + end + len("</pre>")
		i = prevEnd
	}

	var samples []model.Sample
	var pending *model.Sample
	for _, b := range blocks {
		switch {
		case strings.Contains(b.label, "вывод") || strings.Contains(b.label, "выходные"):
			if pending != nil {
				pending.Output = b.text
				samples = append(samples, *pending)
				pending = nil
			}
		case strings.Contains(b.label, "ввод") || strings.Contains(b.label, "входные"):
			pending = &model.Sample{Input: b.text}
		}
	}
	return samples
}

// labelBefore returns the lowercased text between two slides of the region.
func labelBefore(region string, from, to int) string {
	if from > to || to > len(region) {
		return ""
	}
	return strings.ToLower(textify(region[from:to]))
}

// parseSidebar walks the sidebar and separates the author solution from the
// five solutions offered for hacking, keeping document order.
func parseSidebar(side string) (correct materialLink, wrong []materialLink) {
	correctAt := strings.Index(side, "Верное решение")
	wrongAt := strings.Index(side, "Решения для взлома")

	for i := 0; i < len(side); {
		rel := strings.Index(side[i:], `href="/materials/`)
		if rel < 0 {
			break
		}
		pos := i + rel
		idStart := pos + len(`href="/materials/`)
		idEnd := idStart
		for idEnd < len(side) && side[idEnd] >= '0' && side[idEnd] <= '9' {
			idEnd++
		}
		if idEnd == idStart {
			i = idStart
			continue
		}
		gt := strings.IndexByte(side[idEnd:], '>')
		if gt < 0 {
			break
		}
		textStart := idEnd + gt + 1
		textEnd := strings.Index(side[textStart:], "</a>")
		if textEnd < 0 {
			break
		}
		link := materialLink{
			Path: "/materials/" + side[idStart:idEnd],
			File: cleanLinkText(textify(side[textStart : textStart+textEnd])),
		}
		if wrongAt < 0 || pos < wrongAt {
			if correct.Path == "" && (correctAt < 0 || pos > correctAt) {
				correct = link
			}
		} else {
			wrong = append(wrong, link)
		}
		i = textStart + textEnd + len("</a>")
	}
	if len(wrong) > 5 {
		wrong = wrong[:5]
	}
	return correct, wrong
}

// cleanLinkText turns "↓ 1-correct.py" into "1-correct.py".
func cleanLinkText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "↓↑ ")
	return strings.TrimSpace(s)
}

// lastHeadingText returns the text of the last <hN> element in the fragment.
func lastHeadingText(fragment, tag string) string {
	text := ""
	for i := 0; ; {
		pos := indexFold(fragment[i:], "<"+tag)
		if pos < 0 {
			break
		}
		start := i + pos
		gt := strings.IndexByte(fragment[start:], '>')
		if gt < 0 {
			break
		}
		body := start + gt + 1
		end := indexFold(fragment[body:], "</"+tag)
		if end < 0 {
			break
		}
		text = textify(fragment[body : body+end])
		i = body + end + len("</"+tag)
	}
	return strings.TrimSpace(text)
}

// cutToFrom returns the span from marker to the first end marker after it.
func cutToFrom(doc, marker, end string) (string, bool) {
	i := strings.Index(doc, marker)
	if i < 0 {
		return "", false
	}
	rest := doc[i:]
	j := strings.Index(rest, end)
	if j < 0 {
		return "", false
	}
	return rest[:j], true
}

// parseLimits reads "Время — 2 с CPU", "Порог TL — 4 с CPU" and
// "Память: 256 МиБ" out of the limits block. Task 3 publishes no intended time
// at all, so a missing value falls back to the other one of the pair.
func parseLimits(fragment string) model.Limits {
	var lim model.Limits
	// Each limit is one <span>; splitting on the closing tag keeps "Время" and
	// "Память" apart, which a plain text pass would merge into one line.
	parts := strings.Split(fragment, "</span>")
	if len(parts) < 2 {
		parts = strings.Split(textify(fragment), "\n")
	}
	for _, part := range parts {
		line := textify(part)
		low := strings.ToLower(line)
		switch {
		case strings.Contains(low, "памят"):
			if v, ok := firstNumber(line); ok {
				lim.MemoryMB = int(v)
			}
		case strings.Contains(low, "порог") || strings.Contains(low, "tl"):
			if v, ok := milliseconds(low); ok {
				lim.TLMS = v
			}
		case strings.Contains(low, "врем"):
			if v, ok := milliseconds(low); ok {
				lim.TimeMS = v
			}
		}
	}
	if lim.TimeMS == 0 {
		lim.TimeMS = lim.TLMS
	}
	if lim.TLMS == 0 {
		lim.TLMS = lim.TimeMS
	}
	return lim
}

// milliseconds converts "2 с" to 2000 and leaves "2000 мс" alone.
func milliseconds(low string) (int, bool) {
	v, ok := firstNumber(low)
	if !ok {
		return 0, false
	}
	if strings.Contains(low, "мс") || strings.Contains(low, "ms") {
		return int(v), true
	}
	return int(v*1000 + 0.5), true
}

// firstNumber returns the first decimal number in s, accepting both the comma
// and the dot as the decimal separator.
func firstNumber(s string) (float64, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j < len(s) && (s[j] == ',' || s[j] == '.') && j+1 < len(s) && s[j+1] >= '0' && s[j+1] <= '9' {
			k := j + 1
			for k < len(s) && s[k] >= '0' && s[k] <= '9' {
				k++
			}
			j = k
		}
		lit := strings.ReplaceAll(s[i:j], ",", ".")
		v, err := strconv.ParseFloat(lit, 64)
		if err != nil {
			continue
		}
		return v, true
	}
	return 0, false
}

// byteUnits maps a lowercase unit prefix to its size in bytes. "Мб" means a
// mebibyte on these pages, so 1 Мб is 1048576 bytes.
var byteUnits = []struct {
	prefix string
	size   int
}{
	{"мб", 1 << 20}, {"mib", 1 << 20}, {"мбa", 1 << 20},
	{"кб", 1 << 10}, {"kib", 1 << 10}, {"кба", 1 << 10},
	{"гб", 1 << 30}, {"gib", 1 << 30}, {"гба", 1 << 30},
}

// parseMaxInputB looks for an explicit input size limit such as
// "Размер входа не превышает 1 Мб" and returns it in bytes, or 0 when the
// statement does not publish one.
func parseMaxInputB(text string) int {
	low := strings.ToLower(text)
	idx := strings.Index(low, "размер входа")
	if idx < 0 {
		return 0
	}
	window := low[idx:]
	if len(window) > 160 {
		window = window[:160]
	}
	for i := 0; i < len(window); i++ {
		if window[i] < '0' || window[i] > '9' {
			continue
		}
		start := i
		for i < len(window) && (window[i] >= '0' && window[i] <= '9' || window[i] == ',' || window[i] == '.') {
			i++
		}
		num, err := strconv.ParseFloat(strings.ReplaceAll(window[start:i], ",", "."), 64)
		if err != nil || num <= 0 {
			continue
		}
		j := i
		for j < len(window) && (window[j] == ' ' || window[j] == '\u00a0') {
			j++
		}
		unit := window[j:]
		for _, u := range byteUnits {
			if strings.HasPrefix(unit, u.prefix) {
				return int(num * float64(u.size))
			}
		}
	}
	return 0
}

// detectAnswerMode reports whether the statement admits several correct
// answers. It is a heuristic on the wording, and "unknown" is the safe default
// because the runner then compares by tokens only.
func detectAnswerMode(sections ...string) model.AnswerMode {
	text := strings.ToLower(strings.Join(sections, "\n"))
	for _, phrase := range []string{
		"любой из них", "любой из", "любую из", "любое из", "любой правильн",
		"выведите любой", "вывести любой", "любом порядке", "в любом порядк",
		"любая из",
	} {
		if strings.Contains(text, phrase) {
			return model.AnswerMulti
		}
	}
	return model.AnswerUnknown
}

// detectLang decides the language of a solution. The sidebar link text carries
// the original file name ("2-correct.cpp"), so its extension is authoritative;
// content sniffing covers pages where the text has no extension.
func detectLang(linkText, source string) string {
	name := strings.ToLower(cleanLinkText(linkText))
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		switch name[i:] {
		case ".py", ".py3":
			return "py"
		case ".cpp", ".cc", ".cxx", ".c++", ".hpp":
			return "cpp"
		}
	}
	low := strings.ToLower(source)
	switch {
	case strings.Contains(low, "#include"), strings.Contains(low, "using namespace std"),
		strings.Contains(low, "int main("):
		return "cpp"
	case strings.Contains(low, "def "), strings.Contains(low, "import "),
		strings.Contains(low, "print("), strings.Contains(low, "input()"):
		return "py"
	}
	return "py"
}

// extForLang is the on-disk extension of a language.
func extForLang(lang string) string {
	if lang == "cpp" {
		return ".cpp"
	}
	return ".py"
}
