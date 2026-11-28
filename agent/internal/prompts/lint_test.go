package prompts

import (
	"strings"
	"testing"
)

func TestBufferTableResolvesConstants(t *testing.T) {
	src := `#include <vector>
#define MAXN 100000
const int LIM = 2 * MAXN + 5;
int adj[MAXN + 2], dist[LIM];
long long cnt[1e5 + 1];
int edgeB[10002];
char grid[505][505];
int main(){ int n; int x = adj[n]; std::vector<int> v(n); return x; }
`
	got := BufferTable(src)
	for _, want := range []string{"adj[MAXN + 2 = 100002]", "dist[LIM = 200005]", "cnt[100001]", "edgeB[10002]", "grid[505][505]"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "x[") || strings.Contains(got, "v(") {
		t.Fatalf("expressions must not be reported:\n%s", got)
	}
}

func TestBufferTableEmptyForPython(t *testing.T) {
	if got := BufferTable("a = [0] * n\nprint(a[3])\n"); got != "" {
		t.Fatalf("got %q", got)
	}
}
