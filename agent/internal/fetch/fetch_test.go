package fetch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"hackagent/internal/model"
)

// fixtures is the offline corpus captured from the live cabinet: the raw HTML
// of problems 1 and 2, the task index and two raw material files.
type fixtureServer struct {
	*httptest.Server
	mu   sync.Mutex // the fetcher downloads materials concurrently
	hits map[string]int
}

func newFixtureServer(t *testing.T) *fixtureServer {
	t.Helper()
	fs := &fixtureServer{hits: map[string]int{}}
	fs.Server = httptest.NewServer(http.HandlerFunc(fs.handle))
	t.Cleanup(fs.Close)
	return fs
}

func (f *fixtureServer) hitCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *fixtureServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.URL.Path]++
	f.mu.Unlock()
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return nil
		}
		return raw
	}
	switch r.URL.Path {
	case "/tasks":
		w.Write(read("tasklist.html"))
	case "/tasks/1":
		w.Write(read("task1.html"))
	case "/tasks/2":
		w.Write(read("task2.html"))
	case "/tasks/3":
		w.Write(read("task3.html"))
	case "/tasks/9":
		w.Write(read("task9.html"))
	case "/materials/1":
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''1-correct.py")
		w.Write(read("material1.py"))
	case "/materials/7":
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''2-correct.cpp")
		w.Write(read("material7.cpp"))
	default:
		if strings.HasPrefix(r.URL.Path, "/materials/") {
			// Any other material: a stub body, the language comes from the link text.
			w.Write([]byte("import sys\nprint(0)\n"))
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func optsFor(srv *httptest.Server, dir string) Options {
	return Options{
		BaseURL: srv.URL,
		Cookie:  "test-session",
		Dir:     dir,
		Client:  srv.Client(),
	}
}

func TestOneProblem1(t *testing.T) {
	srv := newFixtureServer(t)
	dir := t.TempDir()

	task, err := One(context.Background(), optsFor(srv.Server, dir), 1)
	if err != nil {
		t.Fatalf("One: %v", err)
	}

	if task.ID != 1 {
		t.Errorf("ID = %d, want 1", task.ID)
	}
	if task.Title != "Скорая помощь" {
		t.Errorf("Title = %q, want %q", task.Title, "Скорая помощь")
	}
	want := model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256}
	if task.Limits != want {
		t.Errorf("Limits = %+v, want %+v", task.Limits, want)
	}
	if len(task.Samples) == 0 {
		t.Fatal("no samples parsed")
	}
	if got := task.Samples[0]; got.Input != "89 20 41 1 11" || got.Output != "2 3" {
		t.Errorf("sample[0] = %+v, want input %q output %q", got, "89 20 41 1 11", "2 3")
	}
	if task.Correct.Lang != "py" {
		t.Errorf("correct lang = %q, want py", task.Correct.Lang)
	}
	if task.Correct.Name != "1-correct" {
		t.Errorf("correct name = %q, want 1-correct", task.Correct.Name)
	}
	if len(task.Wrong) != 5 {
		t.Fatalf("wrong solutions = %d, want 5", len(task.Wrong))
	}
	for i, sol := range task.Wrong {
		wantName := "1-" + string(rune('1'+i))
		if sol.Name != wantName {
			t.Errorf("wrong[%d].Name = %q, want %q", i, sol.Name, wantName)
		}
		if sol.Lang != "py" {
			t.Errorf("wrong[%d].Lang = %q, want py", i, sol.Lang)
		}
		if !filepath.IsAbs(sol.Path) {
			t.Errorf("wrong[%d].Path = %q, want absolute", i, sol.Path)
		}
		if sol.Source == "" {
			t.Errorf("wrong[%d].Source empty", i)
		}
	}
	if strings.Contains(task.Statement, "Верное решение") || strings.Contains(task.Statement, "Решения для взлома") {
		t.Error("statement leaked sidebar text")
	}
	if !strings.Contains(task.Statement, "Бригада скорой помощи") {
		t.Error("statement missing description text")
	}
	if !strings.Contains(task.Statement, "Формат ввода") || !strings.Contains(task.Statement, "Формат вывода") {
		t.Error("statement missing input/output sections")
	}
	if !strings.Contains(task.Statement, "89 20 41 1 11") {
		t.Error("statement missing sample payload")
	}
	if task.AnswerMode != model.AnswerUnknown {
		t.Errorf("AnswerMode = %q, want %q", task.AnswerMode, model.AnswerUnknown)
	}
}

func TestOneProblem2(t *testing.T) {
	srv := newFixtureServer(t)
	task, err := One(context.Background(), optsFor(srv.Server, t.TempDir()), 2)
	if err != nil {
		t.Fatalf("One: %v", err)
	}
	if task.Title != "Алгоритм Евклида" {
		t.Errorf("Title = %q", task.Title)
	}
	if len(task.Samples) != 1 {
		t.Fatalf("samples = %d, want 1", len(task.Samples))
	}
	if got := task.Samples[0]; got.Input != "12\n14" || got.Output != "2" {
		t.Errorf("sample[0] = %+v", got)
	}
	if task.Correct.Lang != "cpp" {
		t.Errorf("correct lang = %q, want cpp (link text 2-correct.cpp)", task.Correct.Lang)
	}
	if len(task.Wrong) != 5 {
		t.Fatalf("wrong = %d, want 5", len(task.Wrong))
	}
	// The description of problem 2 has no "Описание задачи" heading.
	if !strings.Contains(task.Statement, "наибольший общий делитель") {
		t.Error("statement missing heading-less description")
	}
}

func TestFilesWritten(t *testing.T) {
	srv := newFixtureServer(t)
	dir := t.TempDir()
	task, err := One(context.Background(), optsFor(srv.Server, dir), 1)
	if err != nil {
		t.Fatalf("One: %v", err)
	}
	taskDir := filepath.Join(dir, "tasks", "1")
	stmt, err := os.ReadFile(filepath.Join(taskDir, "statement.md"))
	if err != nil {
		t.Fatalf("statement.md: %v", err)
	}
	if string(stmt) != task.Statement {
		t.Error("statement.md differs from task.Statement")
	}
	if !strings.HasPrefix(string(stmt), "# Скорая помощь") {
		t.Errorf("statement.md must start with the title, got %q", firstLine(string(stmt)))
	}

	var samples []model.Sample
	raw, err := os.ReadFile(filepath.Join(taskDir, "samples.json"))
	if err != nil {
		t.Fatalf("samples.json: %v", err)
	}
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatalf("samples.json: %v", err)
	}
	if len(samples) != 3 {
		t.Errorf("samples.json has %d samples, want 3", len(samples))
	}
	if _, err := os.Stat(filepath.Join(taskDir, "correct.py")); err != nil {
		t.Errorf("correct.py: %v", err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := os.Stat(filepath.Join(taskDir, "wrong-"+itoa(i)+".py")); err != nil {
			t.Errorf("wrong-%d.py: %v", i, err)
		}
	}
	if task.Correct.Path != filepath.Join(taskDir, "correct.py") {
		t.Errorf("correct path = %q", task.Correct.Path)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	srv := newFixtureServer(t)
	dir := t.TempDir()
	ctx := context.Background()
	if _, err := One(ctx, optsFor(srv.Server, dir), 1); err != nil {
		t.Fatalf("One(1): %v", err)
	}
	if _, err := One(ctx, optsFor(srv.Server, dir), 2); err != nil {
		t.Fatalf("One(2): %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "tasks", "manifest.json"))
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	// The manifest must use the documented snake_case field names.
	var generic []map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("manifest is not a JSON array: %v", err)
	}
	if len(generic) != 2 {
		t.Fatalf("manifest has %d tasks, want 2", len(generic))
	}
	for _, key := range []string{"id", "title", "statement", "limits", "samples", "correct", "wrong", "answer_mode"} {
		if _, ok := generic[0][key]; !ok {
			t.Errorf("manifest task missing key %q", key)
		}
	}
	lim, _ := generic[0]["limits"].(map[string]any)
	for _, key := range []string{"time_ms", "tl_ms", "memory_mb", "max_input_b"} {
		if _, ok := lim[key]; !ok {
			t.Errorf("limits missing key %q", key)
		}
	}

	loaded, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded %d tasks, want 2", len(loaded))
	}
	if loaded[0].Title != "Скорая помощь" || loaded[1].Title != "Алгоритм Евклида" {
		t.Errorf("titles = %q, %q", loaded[0].Title, loaded[1].Title)
	}
	if loaded[0].Limits != (model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256}) {
		t.Errorf("limits lost in round trip: %+v", loaded[0].Limits)
	}
	if loaded[1].Correct.Lang != "cpp" {
		t.Errorf("correct lang lost: %q", loaded[1].Correct.Lang)
	}
	if len(loaded[0].Wrong) != 5 || len(loaded[0].Samples) != 3 {
		t.Errorf("wrong/samples lost: %d/%d", len(loaded[0].Wrong), len(loaded[0].Samples))
	}
	if loaded[0].Statement != loaded[0].Statement {
		t.Fatal("unreachable")
	}
}

// The CLI in cmd/hackagent re-writes the manifest with plain encoding/json on
// model.Task, so LoadManifest must also read that shape.
func TestLoadManifestGoFieldNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	tasks := []model.Task{{
		ID:         7,
		Title:      "Турнир",
		Statement:  "text",
		Limits:     model.Limits{TimeMS: 1000, TLMS: 2000, MemoryMB: 512, MaxInputB: 1024},
		Samples:    []model.Sample{{Input: "1", Output: "2"}},
		Correct:    model.Solution{Name: "7-correct", Lang: "py", Path: "/x/correct.py", Source: "print(1)"},
		Wrong:      []model.Solution{{Name: "7-1", Lang: "cpp", Path: "/x/wrong-1.cpp", Source: "int main(){}"}},
		AnswerMode: model.AnswerMulti,
	}}
	raw, err := json.Marshal(tasks)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tasks", "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("tasks = %d", len(got))
	}
	if got[0].Limits != tasks[0].Limits {
		t.Errorf("limits = %+v, want %+v", got[0].Limits, tasks[0].Limits)
	}
	if got[0].Correct.Source != "print(1)" || got[0].Wrong[0].Lang != "cpp" {
		t.Errorf("solutions lost: %+v %+v", got[0].Correct, got[0].Wrong)
	}
	if got[0].AnswerMode != model.AnswerMulti {
		t.Errorf("answer mode = %q", got[0].AnswerMode)
	}
}

func TestAll(t *testing.T) {
	srv := newFixtureServer(t)
	dir := t.TempDir()
	// Restrict the index to the two problems we have fixtures for.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks" {
			w.Write([]byte(`<section class="task-list">` +
				`<a class="card task-card" href="/tasks/2"><h3>two</h3></a>` +
				`<a class="card task-card" href="/tasks/1"><h3>one</h3></a></section>`))
			return
		}
		srv.handle(w, r)
	})

	tasks, err := All(context.Background(), optsFor(srv.Server, dir))
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(tasks))
	}
	if tasks[0].ID != 1 || tasks[1].ID != 2 {
		t.Errorf("tasks not sorted by id: %d, %d", tasks[0].ID, tasks[1].ID)
	}
	loaded, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(loaded) != 2 {
		t.Errorf("manifest tasks = %d, want 2", len(loaded))
	}
}

func TestNoCookie(t *testing.T) {
	srv := newFixtureServer(t)
	o := optsFor(srv.Server, t.TempDir())
	o.Cookie = ""
	t.Setenv("HACK_COOKIE", "")
	_, err := One(context.Background(), o, 1)
	if err == nil || !strings.Contains(err.Error(), "cookie") {
		t.Fatalf("err = %v, want a cookie error", err)
	}
	if srv.hitCount("/tasks/1") != 0 {
		t.Error("request sent without a cookie")
	}
}

func TestCookieFromEnv(t *testing.T) {
	srv := newFixtureServer(t)
	t.Setenv("HACK_COOKIE", "from-env")
	o := optsFor(srv.Server, t.TempDir())
	o.Cookie = ""

	// One downloads materials concurrently, so the capture must be guarded.
	var mu sync.Mutex
	var seen string
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Get("Cookie")
		mu.Unlock()
		srv.handle(w, r)
	})
	if _, err := One(context.Background(), o, 1); err != nil {
		t.Fatalf("One: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen != "hc_session=from-env" {
		t.Errorf("Cookie header = %q", seen)
	}
}

func TestRetryOnServerError(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tasks/1" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		calls++
		if calls <= 2 {
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		raw, err := os.ReadFile(filepath.Join("testdata", "task1.html"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Write(raw)
	}))
	defer srv.Close()

	// The materials are missing on this server, so One fails after the page
	// itself succeeded; only the page retries are counted.
	_, err := One(context.Background(), optsFor(srv, t.TempDir()), 1)
	if err == nil {
		t.Fatal("want a material error on this server")
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
}

func TestStatusErrors(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{http.StatusUnauthorized, "cookie"},
		{http.StatusNotFound, "404"},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", c.code)
		}))
		_, err := One(context.Background(), optsFor(srv, t.TempDir()), 1)
		srv.Close()
		if err == nil {
			t.Fatalf("status %d: want error", c.code)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("status %d: err = %v, want it to mention %q", c.code, err, c.want)
		}
		if !strings.Contains(err.Error(), "problem 1") {
			t.Errorf("status %d: err = %v, want it to mention problem 1", c.code, err)
		}
	}
}

func TestContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := One(ctx, optsFor(srv, t.TempDir()), 1); err == nil {
		t.Fatal("want error on canceled context")
	}
}

func TestParseLimits(t *testing.T) {
	cases := []struct {
		name string
		html string
		want model.Limits
	}{
		{
			name: "full",
			html: `<div class="problem-limits"><span>Время — 2 с CPU</span><span>Порог TL — 4 с CPU</span><span>Память: 256 МиБ</span></div>`,
			want: model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		},
		{
			name: "thin space and fractional",
			html: `<div class="problem-limits"><span>Время — 1,5 с CPU</span><span>Порог TL — 0,5 с CPU</span><span>Память: 512 МиБ</span></div>`,
			want: model.Limits{TimeMS: 1500, TLMS: 500, MemoryMB: 512},
		},
		{
			name: "no intended time: fall back to the kill threshold",
			html: `<div class="problem-limits"><span>Порог TL — 0,5 с CPU</span><span>Память: 256 МиБ</span></div>`,
			want: model.Limits{TimeMS: 500, TLMS: 500, MemoryMB: 256},
		},
		{
			name: "milliseconds unit",
			html: `<div class="problem-limits"><span>Время — 2000 мс</span><span>Порог TL — 4000 мс</span><span>Память: 1024 МиБ</span></div>`,
			want: model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 1024},
		},
		{
			name: "empty",
			html: `<div class="problem-limits"></div>`,
			want: model.Limits{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseLimits(c.html); got != c.want {
				t.Errorf("parseLimits = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestParseMaxInput(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"<p>Размер входа не превышает 1 Мб.</p>", 1 << 20},
		{"<p>размер входа не превышает 2 МБ</p>", 2 << 20},
		{"<p>Размер входа не превосходит 64 Кб</p>", 64 << 10},
		{"<p>Размер входа не превышает 1 MiB</p>", 1 << 20},
		{"<p>Ничего про размер</p>", 0},
		{"", 0},
	}
	for _, c := range cases {
		if got := parseMaxInputB(c.text); got != c.want {
			t.Errorf("parseMaxInputB(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

func TestLangDetection(t *testing.T) {
	cases := []struct {
		link, source string
		want         string
	}{
		{"↓ 1-correct.py", "#include <iostream>", "py"},
		{"↓ 2-correct.cpp", "print(1)", "cpp"},
		{"↓ 7-1.cc", "", "cpp"},
		{"↓ 9-2.PY", "", "py"},
		{"↓ 3-3", "#include <vector>", "cpp"},
		{"↓ 3-4", "def main():\n  pass", "py"},
		{"↓ 3-5", "", "py"},
	}
	for _, c := range cases {
		if got := detectLang(c.link, c.source); got != c.want {
			t.Errorf("detectLang(%q, %q) = %q, want %q", c.link, c.source, got, c.want)
		}
	}
}

func TestTextify(t *testing.T) {
	html := `<p>Простое $K_1$ &amp; текст</p>
<p>второй</p><ul><li><p>пункт</p></li></ul><pre><code>a  b
  c
</code></pre>`
	got := textify(html)
	for _, want := range []string{"Простое $K_1$ & текст", "второй", "пункт", "a  b\n  c"} {
		if !strings.Contains(got, want) {
			t.Errorf("textify output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "<p>") || strings.Contains(got, "&amp;") {
		t.Errorf("textify left markup: %s", got)
	}
}

func TestSampleTextTrimmed(t *testing.T) {
	srv := newFixtureServer(t)
	task, err := One(context.Background(), optsFor(srv.Server, t.TempDir()), 1)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range task.Samples {
		if strings.HasSuffix(s.Input, "\n") || strings.HasSuffix(s.Output, "\n") {
			t.Errorf("sample %d has a trailing newline: %q / %q", i, s.Input, s.Output)
		}
	}
	// Multi-line sample input of problem 2 keeps its inner newline.
	task2, err := One(context.Background(), optsFor(srv.Server, t.TempDir()), 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := task2.Samples[0].Input; got != "12\n14" {
		t.Errorf("multi-line sample input = %q", got)
	}
}

// TestLive hits the real cabinet. It only runs when HACK_COOKIE is set:
//
//	HACK_COOKIE=<hex> go test ./internal/fetch -run TestLive -v
func TestLive(t *testing.T) {
	if os.Getenv("HACK_COOKIE") == "" {
		t.Skip("HACK_COOKIE not set")
	}
	dir := t.TempDir()
	for _, id := range []int{1, 2} {
		task, err := One(context.Background(), Options{Dir: dir}, id)
		if err != nil {
			t.Fatalf("One(%d): %v", id, err)
		}
		if task.Title == "" || len(task.Samples) == 0 || len(task.Wrong) != 5 {
			t.Fatalf("problem %d incomplete: %+v", id, task)
		}
		t.Logf("task %d %q limits=%+v samples=%d correct=%s", task.ID, task.Title, task.Limits, len(task.Samples), task.Correct.Lang)
	}
	if _, err := os.Stat(filepath.Join(dir, "tasks", "manifest.json")); err != nil {
		t.Fatalf("manifest: %v", err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Problem 5 of the contest publishes "Примечания" after the samples; the parser
// must not stop reading at the first sample heading.
func TestParseStatementNotesAfterSamples(t *testing.T) {
	stmt := `<div class="statement"><p>Описание без заголовка.</p>
<h2>Формат ввода</h2><p>Ввод.</p>
<h2>Формат вывода</h2><p>Вывод.</p>
<h3>Пример 1</h3><p><strong>Ввод</strong></p><pre><code>5
</code></pre><p><strong>Вывод</strong></p><pre><code>6
</code></pre>
<h2>Примечания</h2><ol><li><p>Первое замечание.</p></li></ol>
</div>`
	desc, in, out, notes, samples := parseStatement(stmt)
	if !strings.Contains(desc, "Описание без заголовка") {
		t.Errorf("desc = %q", desc)
	}
	if in == "" || out == "" {
		t.Errorf("input/output missing: %q %q", in, out)
	}
	if !strings.Contains(notes, "Первое замечание") {
		t.Errorf("notes lost: %q", notes)
	}
	if len(samples) != 1 || samples[0].Input != "5" || samples[0].Output != "6" {
		t.Fatalf("samples = %+v", samples)
	}
	if strings.Contains(desc, "Примечания") || strings.Contains(desc, "5") {
		t.Errorf("desc absorbed a later section: %q", desc)
	}
}

func TestParseStatementSampleLabels(t *testing.T) {
	for _, label := range [][2]string{{"Ввод", "Вывод"}, {"Входные данные", "Выходные данные"}} {
		stmt := `<p>Условие.</p><h3>Пример</h3>` +
			`<p><strong>` + label[0] + `</strong></p><pre><code>1 2
</code></pre>` +
			`<p><strong>` + label[1] + `</strong></p><pre><code>3
</code></pre>`
		_, _, _, _, samples := parseStatement(stmt)
		if len(samples) != 1 {
			t.Fatalf("labels %v: samples = %+v", label, samples)
		}
		if samples[0].Input != "1 2" || samples[0].Output != "3" {
			t.Errorf("labels %v: %+v", label, samples[0])
		}
	}
}

func TestParseSamplesMultipleAndEscaped(t *testing.T) {
	stmt := `<h3>Пример 1</h3><p><strong>Ввод</strong></p><pre><code>a &lt; b
</code></pre>` +
		`<p><strong>Вывод</strong></p><pre><code>YES
</code></pre>` +
		`<h3>Пример 2</h3><p><strong>Ввод</strong></p><pre><code>c &amp; d
</code></pre>` +
		`<p><strong>Вывод</strong></p><pre><code>NO
</code></pre>`
	_, _, _, _, samples := parseStatement(stmt)
	if len(samples) != 2 {
		t.Fatalf("samples = %+v", samples)
	}
	if samples[0].Input != "a < b" || samples[0].Output != "YES" {
		t.Errorf("sample 0 = %+v", samples[0])
	}
	if samples[1].Input != "c & d" || samples[1].Output != "NO" {
		t.Errorf("sample 1 = %+v", samples[1])
	}
}

func TestDetectAnswerMode(t *testing.T) {
	if got := detectAnswerMode("требуется вывести любой из них"); got != model.AnswerMulti {
		t.Errorf("got %q, want multi", got)
	}
	if got := detectAnswerMode("Выведите два числа"); got != model.AnswerUnknown {
		t.Errorf("got %q, want unknown", got)
	}
}

// TestFixtureRegressions pins, per captured page, the facts that broke once:
// sample count, the presence of both format sections in the statement, the
// limits (including the comma decimal and the missing "Время" span of task 3)
// and the explicit input size of task 9.
func TestFixtureRegressions(t *testing.T) {
	cases := []struct {
		id        int
		title     string
		samples   int
		limits    model.Limits
		firstIn   string
		firstOut  string
		correct   string
		wrongLang string
	}{
		{1, "Скорая помощь", 3, model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256}, "89 20 41 1 11", "2 3", "py", "py"},
		{2, "Алгоритм Евклида", 1, model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256}, "12\n14", "2", "cpp", "cpp"},
		{3, "Файловый менеджер", 1, model.Limits{TimeMS: 500, TLMS: 500, MemoryMB: 256}, "6\na\nb\nc\nd\ne\nf\n4\n4 3 1 6", "2\nAlt\nd\n1\nup\n2\nAlt\na\n1\nup", "cpp", "cpp"},
		{9, "Фибоначчи возвращается", 1, model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256, MaxInputB: 1 << 20}, "8\n1\n2\n3\n4\n5\n6\n7\n8", "Yes\nYes\nYes\nNo\nYes\nNo\nNo\nYes", "py", "py"},
	}
	srv := newFixtureServer(t)
	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			task, err := One(context.Background(), optsFor(srv.Server, t.TempDir()), c.id)
			if err != nil {
				t.Fatalf("One(%d): %v", c.id, err)
			}
			if task.Title != c.title {
				t.Errorf("title = %q, want %q", task.Title, c.title)
			}
			if task.Limits != c.limits {
				t.Errorf("limits = %+v, want %+v", task.Limits, c.limits)
			}
			if len(task.Samples) != c.samples {
				t.Fatalf("samples = %d, want %d", len(task.Samples), c.samples)
			}
			if task.Samples[0].Input != c.firstIn || task.Samples[0].Output != c.firstOut {
				t.Errorf("sample[0] = %q / %q, want %q / %q", task.Samples[0].Input, task.Samples[0].Output, c.firstIn, c.firstOut)
			}
			if task.Correct.Lang != c.correct {
				t.Errorf("correct lang = %q, want %q", task.Correct.Lang, c.correct)
			}
			if len(task.Wrong) != 5 {
				t.Fatalf("wrong = %d, want 5", len(task.Wrong))
			}
			for i, w := range task.Wrong {
				if w.Lang != c.wrongLang {
					t.Errorf("wrong[%d].Lang = %q, want %q", i, w.Lang, c.wrongLang)
				}
			}
			for _, want := range []string{"# " + c.title, "## Описание задачи", "## Формат ввода", "## Формат вывода", "## Примеры", "```text\n" + c.firstIn + "\n```"} {
				if !strings.Contains(task.Statement, want) {
					t.Errorf("statement missing %q", want)
				}
			}
			if n := strings.Count(task.Statement, "Описание задачи"); n != 1 {
				t.Errorf("statement mentions 'Описание задачи' %d times, want 1", n)
			}
			for _, leak := range []string{"Верное решение", "Решения для взлома", "Мои тесты", "Отправить контртест"} {
				if strings.Contains(task.Statement, leak) {
					t.Errorf("statement leaked sidebar text %q", leak)
				}
			}
			// The format sections must come after the description and before the samples.
			desc := strings.Index(task.Statement, "## Описание задачи")
			in := strings.Index(task.Statement, "## Формат ввода")
			out := strings.Index(task.Statement, "## Формат вывода")
			ex := strings.Index(task.Statement, "## Примеры")
			if !(desc < in && in < out && out < ex) {
				t.Errorf("section order wrong: desc=%d in=%d out=%d examples=%d", desc, in, out, ex)
			}
		})
	}
}

// A limits block without the "Время" span, as task 3 publishes it, must map
// the comma-decimal TL onto both values.
func TestParseLimitsFromTask3Fixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "task3.html"))
	if err != nil {
		t.Fatal(err)
	}
	page, err := parseProblem(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if want := (model.Limits{TimeMS: 500, TLMS: 500, MemoryMB: 256}); page.Limits != want {
		t.Errorf("limits = %+v, want %+v", page.Limits, want)
	}
	if page.MaxInputB != 0 {
		t.Errorf("task 3 has no input size limit, got %d", page.MaxInputB)
	}
}

func TestSamplePayloadKeepsInnerBlankLines(t *testing.T) {
	stmt := `<h3>Пример</h3><p><strong>Ввод</strong></p><pre><code>1

2
</code></pre><p><strong>Вывод</strong></p><pre><code>ok

</code></pre>`
	_, _, _, _, samples := parseStatement(stmt)
	if len(samples) != 1 {
		t.Fatalf("samples = %+v", samples)
	}
	if samples[0].Input != "1\n\n2" {
		t.Errorf("input = %q, inner blank line must survive", samples[0].Input)
	}
	// Only one trailing newline is removed; a second one is data.
	if samples[0].Output != "ok\n" {
		t.Errorf("output = %q, want %q", samples[0].Output, "ok\n")
	}
}
