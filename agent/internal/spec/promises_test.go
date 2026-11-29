package spec

import (
	"strings"
	"testing"
)

func TestPromisesAndCoverage(t *testing.T) {
	statement := "# T\n\n## Описание задачи\n\nПодрядчики известили НГУ.\n\nГарантируется, что места установки блоков не пересекаются друг с другом.\n\n## Формат ввода\n\nВ первой строке N ($1 \\le N \\le 10^5$). Сумма $n$ не превышает $2 \\cdot 10^5$.\n\n## Формат вывода\n\nВыведите различные числа.\n"
	ps := Promises(statement)
	if len(ps) != 2 || !strings.Contains(ps[0], "не пересекаются") || !strings.Contains(ps[1], "не превышает") {
		t.Fatalf("promises: %q", ps)
	}
	src := "void spec(IO& io) {\n // P2: implied by the bound passed to io.size\n io.ensure(ok, \"P1: blocks do not intersect\");\n}"
	if m := MissingPromises(src, ps); len(m) != 0 {
		t.Fatalf("covered spec flagged: %v", m)
	}
	if m := MissingPromises("void spec(IO& io) {}", ps); len(m) != 2 {
		t.Fatalf("uncovered spec not flagged: %v", m)
	}
	if got := Promises("## Формат ввода\n\nОдно число."); len(got) != 0 {
		t.Fatalf("no promises expected: %q", got)
	}
}
