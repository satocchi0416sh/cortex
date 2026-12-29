package verify_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/satocchi0416sh/cortex/internal/claudelog"
	"github.com/satocchi0416sh/cortex/internal/config"
	"github.com/satocchi0416sh/cortex/internal/notion"
	"github.com/satocchi0416sh/cortex/internal/scanner"
	"github.com/satocchi0416sh/cortex/internal/state"
	mdsync "github.com/satocchi0416sh/cortex/internal/sync"
	"github.com/satocchi0416sh/cortex/internal/verify"
)

type page struct {
	blocks  []map[string]any
	session string
	trashed bool
}

// fakeNotion keeps pages, so that the real syncs write what verify then reads.
type fakeNotion struct {
	mu      sync.Mutex
	pages   map[string]*page
	methods []string
	failGet string // page ID whose block listing fails
	next    int
}

func (f *fakeNotion) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.methods = append(f.methods, r.Method)
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	parts := strings.Split(path, "/")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	newBlocks := func() []map[string]any {
		var out []map[string]any
		for _, c := range body["children"].([]any) {
			f.next++
			b := c.(map[string]any)
			b["id"] = "b" + strconv.Itoa(f.next)
			out = append(out, b)
		}
		return out
	}

	var resp any = map[string]any{}
	switch {
	case r.Method == "GET" && parts[0] == "databases":
		props := map[string]any{}
		for _, p := range notion.ClaudeLogRequiredProperties {
			props[p.Name] = map[string]any{"type": p.Type}
		}
		resp = map[string]any{"id": "db", "properties": props}
	case r.Method == "POST" && strings.HasSuffix(path, "/query"):
		want := body["filter"].(map[string]any)["rich_text"].(map[string]any)["equals"]
		results := []map[string]any{}
		for id, p := range f.pages {
			if p.session == want && !p.trashed {
				results = append(results, map[string]any{"id": id})
			}
		}
		resp = map[string]any{"results": results}
	case r.Method == "POST" && path == "pages":
		f.next++
		id := "page-" + strconv.Itoa(f.next)
		p := &page{blocks: newBlocks()}
		if prop, ok := body["properties"].(map[string]any)["Session ID"].(map[string]any); ok {
			p.session = prop["rich_text"].([]any)[0].(map[string]any)["text"].(map[string]any)["content"].(string)
		}
		f.pages[id] = p
		resp = map[string]any{"id": id}
	case r.Method == "PATCH" && parts[0] == "blocks":
		f.pages[parts[1]].blocks = append(f.pages[parts[1]].blocks, newBlocks()...)
	case r.Method == "DELETE":
		for _, p := range f.pages {
			p.blocks = slices.DeleteFunc(p.blocks, func(b map[string]any) bool { return b["id"] == parts[1] })
		}
	case r.Method == "GET" && parts[0] == "blocks":
		if parts[1] == f.failGet {
			http.Error(w, `{"message":"injected"}`, http.StatusBadRequest)
			return
		}
		blocks := f.pages[parts[1]].blocks
		start, _ := strconv.Atoi(r.URL.Query().Get("start_cursor"))
		end := min(start+100, len(blocks))
		resp = map[string]any{"results": append([]map[string]any{}, blocks[start:end]...),
			"has_more": end < len(blocks), "next_cursor": strconv.Itoa(end)}
	case r.Method == "GET" && parts[0] == "pages":
		resp = map[string]any{"url": "https://notion.example/" + parts[1], "in_trash": f.pages[parts[1]].trashed}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

type rewrite struct {
	target *url.URL
	base   http.RoundTripper
}

func (t rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = t.target.Scheme, t.target.Host, t.target.Host
	return t.base.RoundTrip(req)
}

type env struct {
	t        *testing.T
	fake     *fakeNotion
	client   *notion.Client
	cfg      *config.Config
	projects string
	logState string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	f := &fakeNotion{pages: map[string]*page{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The syncs build their own client, so the default transport is replaced:
	// nothing in these tests can reach the real API.
	original := http.DefaultTransport
	http.DefaultTransport = rewrite{target, original}
	t.Cleanup(func() { http.DefaultTransport = original })
	dir := t.TempDir()
	return &env{
		t: t, fake: f,
		client: notion.NewClient(notion.Options{Token: "x", DatabaseID: "db", RPS: 10000}),
		cfg: &config.Config{
			ScanRoot: filepath.Join(dir, "root"), StateFile: filepath.Join(dir, "sync.json"),
			GlobPattern: "*/.serena/memories/*.md", NotionToken: "x", NotionDatabaseID: "db", RPS: 10000,
		},
		projects: filepath.Join(dir, "projects"),
		logState: filepath.Join(dir, "claudelog.json"),
	}
}

func (e *env) write(path, body string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) note(name, body string) string {
	p := filepath.Join(e.cfg.ScanRoot, "proj/.serena/memories", name+".md")
	e.write(p, body)
	return p
}

func (e *env) syncMarkdown() {
	e.t.Helper()
	res, err := mdsync.New(e.cfg, slog.New(slog.DiscardHandler), false).Run(context.Background())
	if err != nil || res.Failed > 0 {
		e.t.Fatalf("sync: %+v %v", res, err)
	}
}

// session writes a session of n turns; every assistant turn uses a tool.
func (e *env) session(id string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `{"type":"user","sessionId":%q,"uuid":"u%d","message":{"content":"question %d"}}`+"\n", id, i, i)
		fmt.Fprintf(&b, `{"type":"assistant","sessionId":%q,"uuid":"a%d","message":{"content":[{"type":"text","text":"answer **%d**\n\n| a |\n|---|\n| 1 |"},{"type":"tool_use","id":"t%d","name":"Bash","input":{}}]}}`+"\n", id, i, i, i)
	}
	p := filepath.Join(e.projects, "proj", id+".jsonl")
	e.write(p, b.String())
	return p
}

func (e *env) syncLog(path string) {
	e.t.Helper()
	st, err := claudelog.LoadState(e.logState)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := claudelog.NewRunner(e.client, "db", path, st, slog.New(slog.DiscardHandler), false).Run(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) targets() []verify.Target {
	e.t.Helper()
	md, err := state.Load(e.cfg.StateFile)
	if err != nil {
		e.t.Fatal(err)
	}
	logs, err := claudelog.LoadState(e.logState)
	if err != nil {
		e.t.Fatal(err)
	}
	paths, err := claudelog.LocateAllJSONLs(e.projects)
	if err != nil {
		e.t.Fatal(err)
	}
	files, err := scanner.Scan(e.cfg.ScanRoot, e.cfg.GlobPattern)
	if err != nil {
		e.t.Fatal(err)
	}
	scanned := map[string]bool{}
	for _, f := range files {
		scanned[f.AbsPath] = true
	}
	return append(verify.MarkdownTargets(md, scanned, ""), verify.ClaudeLogTargets(logs, paths, "")...)
}

// verify runs a check and fails the test if it sent anything but a GET or
// changed a file.
func (e *env) verify(opts verify.Options) verify.Report {
	e.t.Helper()
	before := e.files()
	sent := len(e.fake.methods)
	rep := verify.Run(context.Background(), e.client, e.targets(), opts)
	for _, m := range e.fake.methods[sent:] {
		if m != http.MethodGet {
			e.t.Errorf("verify sent a %s request", m)
		}
	}
	if after := e.files(); after != before {
		e.t.Error("verify changed files")
	}
	return rep
}

func (e *env) files() string {
	var b strings.Builder
	_ = filepath.WalkDir(filepath.Dir(e.logState), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(p)
			fmt.Fprintf(&b, "%s %x\n", p, data)
		}
		return nil
	})
	return b.String()
}

// cut removes blocks [from, to) from a page, as a lost append would have.
func (e *env) cut(pageID string, from, to int) {
	p := e.fake.pages[pageID]
	p.blocks = slices.Delete(p.blocks, from, to)
}

func (e *env) pageOf(kind string) string {
	e.t.Helper()
	for _, t := range e.targets() {
		if t.Kind == kind {
			return t.PageID
		}
	}
	e.t.Fatal("no page of kind " + kind)
	return ""
}

func longNote(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "paragraph %d\n\n", i)
	}
	return b.String()
}

func paragraph(text string) map[string]any {
	return map[string]any{"type": "paragraph", "paragraph": map[string]any{
		"rich_text": []any{map[string]any{"plain_text": text}}}}
}

func TestCompletePagesAndHandEdits(t *testing.T) {
	e := newEnv(t)
	e.note("long", longNote(250)+"```go\nx := 1\n```\n\n> quote\n\n- [ ] task\n\n---\n")
	e.syncMarkdown()
	e.syncLog(e.session("s1", 60))

	if rep := e.verify(verify.Options{}); rep.Complete != 2 || !rep.OK() {
		t.Fatalf("after sync: %+v", rep)
	}
	// Notes added by hand at the start, in the middle and at the end.
	for _, p := range e.fake.pages {
		p.blocks = slices.Insert(p.blocks, 0, paragraph("mine"))
		p.blocks = slices.Insert(p.blocks, 50, paragraph("mine too"))
		p.blocks = append(p.blocks, paragraph("and this"))
	}
	if rep := e.verify(verify.Options{}); rep.Complete != 2 || !rep.OK() {
		t.Fatalf("with added blocks: %+v", rep)
	}
}

func TestMessagesNotYetSyncedAreNotExpected(t *testing.T) {
	e := newEnv(t)
	e.syncLog(e.session("s1", 2))
	e.session("s1", 5)
	if rep := e.verify(verify.Options{}); rep.Complete != 1 || !rep.OK() {
		t.Fatalf("%+v", rep)
	}
}

// The gap is in the middle: later appends followed it, so the last block is
// right, and the added blocks make up the count.
func TestGapIsReportedAndRepaired(t *testing.T) {
	e := newEnv(t)
	note := e.note("long", longNote(250))
	e.syncMarkdown()
	session := e.session("s1", 60)
	e.syncLog(session)
	md, log := e.pageOf(verify.KindMarkdown), e.pageOf(verify.KindClaudeLog)
	e.cut(md, 100, 200)
	e.cut(log, 100, 200)
	for range 150 {
		e.fake.pages[log].blocks = append(e.fake.pages[log].blocks, paragraph("by hand"))
	}

	rep := e.verify(verify.Options{})
	if len(rep.Suspects) != 2 || rep.Complete != 0 {
		t.Fatalf("%+v", rep)
	}
	if s := rep.Suspects[0]; s.Path != note || s.Expected != 250 || s.Found != 150 || s.OnPage != 150 ||
		s.URL != "https://notion.example/"+md {
		t.Errorf("markdown suspect: %+v", s)
	}
	if s := rep.Suspects[1]; s.Path != session || s.Expected-s.Found != 100 || s.OnPage != s.Found+150 {
		t.Errorf("claude-log suspect: %+v", s)
	}
	var out strings.Builder
	rep.Write(&out, 2.5)
	for _, secret := range []string{"paragraph 1", "question", "answer"} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("report shows page text %q", secret)
		}
	}
	for _, want := range []string{note, session, "直し方", "改行を 1 つ足す", "ページを削除",
		"元ファイルが今もある", "ゴミ箱を空にしない", "入れ子の中や表のセルの欠けは対象外"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}

	// The repairs the report suggests, done with the real syncs.
	e.write(note, longNote(250)+"\n")
	e.syncMarkdown()
	e.fake.pages[log].trashed = true
	e.syncLog(session)
	if rep := e.verify(verify.Options{}); rep.Complete != 2 || !rep.OK() {
		t.Fatalf("after repair: %+v", rep)
	}
	if e.pageOf(verify.KindClaudeLog) == log {
		t.Error("claude-log did not create a new page")
	}
}

func TestOnlyTogglesMissing(t *testing.T) {
	e := newEnv(t)
	e.syncLog(e.session("s1", 3))
	p := e.fake.pages[e.pageOf(verify.KindClaudeLog)]
	p.blocks = slices.DeleteFunc(p.blocks, func(b map[string]any) bool { return b["type"] == "toggle" })
	rep := e.verify(verify.Options{})
	if len(rep.Suspects) != 1 || !rep.Suspects[0].OnlyToggles {
		t.Fatalf("%+v", rep)
	}
}

func TestPagesThatCannotBeCompared(t *testing.T) {
	e := newEnv(t)
	gone := e.note("gone", "a\n")
	changed := e.note("changed", "b\n")
	e.note("trashed", "c\n")
	e.syncMarkdown()
	session := e.session("s1", 1)
	e.syncLog(session)
	for _, target := range e.targets() {
		if strings.HasSuffix(target.Path, "trashed.md") {
			e.cut(target.PageID, 0, 1)
			e.fake.pages[target.PageID].trashed = true
		}
	}
	for _, p := range []string{gone, session} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	e.write(changed, "edited\n")

	rep := e.verify(verify.Options{})
	total := 0
	for _, n := range rep.Skipped {
		total += n
	}
	if total != 4 || rep.Skipped["元ファイルが無い"] != 2 || rep.Complete != 0 || !rep.OK() {
		t.Fatalf("%+v", rep)
	}
}

// The state is keyed by the session ID inside the file, which need not be its
// name.
func TestSessionFileWithAnotherName(t *testing.T) {
	e := newEnv(t)
	old := e.session("s1", 2)
	renamed := filepath.Join(filepath.Dir(old), "other-name.jsonl")
	if err := os.Rename(old, renamed); err != nil {
		t.Fatal(err)
	}
	e.syncLog(renamed)
	if rep := e.verify(verify.Options{}); rep.Complete != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestAPIFailureIsNotAGap(t *testing.T) {
	e := newEnv(t)
	e.note("a", "a\n")
	e.note("b", "b\n")
	e.syncMarkdown()
	e.fake.failGet = e.pageOf(verify.KindMarkdown)
	rep := e.verify(verify.Options{})
	if len(rep.Failures) != 1 || len(rep.Suspects) != 0 || rep.Complete != 1 || rep.OK() {
		t.Fatalf("%+v", rep)
	}
}

func TestStopsAfterRepeatedFailures(t *testing.T) {
	e := newEnv(t)
	for i := range 15 {
		e.note(strconv.Itoa(i), "a\n")
	}
	e.syncMarkdown()
	targets := e.targets()
	rep := verify.Run(context.Background(), failing{}, targets, verify.Options{})
	if len(rep.Failures) != 10 || rep.NotChecked[verify.KindMarkdown] != 5 {
		t.Fatalf("%+v", rep)
	}
}

type failing struct{}

func (failing) ListTopBlocks(context.Context, string) ([]notion.TopBlock, error) {
	return nil, fmt.Errorf("401")
}
func (failing) GetPageInfo(context.Context, string) (notion.PageInfo, error) {
	return notion.PageInfo{}, fmt.Errorf("401")
}

func TestLimitAndDryRun(t *testing.T) {
	e := newEnv(t)
	e.note("a", longNote(250))
	e.note("b", "b\n")
	e.syncMarkdown()
	sent := len(e.fake.methods)
	rep := e.verify(verify.Options{DryRun: true})
	if rep.Pages != 2 || rep.Requests != 4 || len(e.fake.methods) != sent {
		t.Fatalf("%+v", rep)
	}
	if rep := e.verify(verify.Options{Limit: 1}); rep.Complete != 1 || len(e.fake.methods) != sent+3 {
		t.Fatalf("%+v, %d requests", rep, len(e.fake.methods)-sent)
	}
}

// The limit counts each kind on its own, and what it leaves out is shown.
func TestLimitPerKind(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"a", "b", "c"} {
		e.note(name, "x\n")
	}
	e.syncMarkdown()
	e.syncLog(e.session("s1", 1))
	e.syncLog(e.session("s2", 1))

	rep := e.verify(verify.Options{Limit: 1})
	if rep.Complete != 2 || rep.OverLimit[verify.KindMarkdown] != 2 || rep.OverLimit[verify.KindClaudeLog] != 1 {
		t.Fatalf("%+v", rep)
	}
	var out strings.Builder
	rep.Write(&out, 2.5)
	if want := "--limit により未確認: claude-log 1 件 / markdown 2 件"; !strings.Contains(out.String(), want) {
		t.Errorf("report lacks %q:\n%s", want, out.String())
	}
}

// A newline does nothing to a file the sync no longer scans, so the report must
// not suggest it.
func TestFileOutsideTheScan(t *testing.T) {
	e := newEnv(t)
	e.note("a", "x\n")
	e.syncMarkdown()
	e.cut(e.pageOf(verify.KindMarkdown), 0, 1)
	e.cfg.ScanRoot = t.TempDir()

	rep := e.verify(verify.Options{})
	if len(rep.Suspects) != 1 || !rep.Suspects[0].OutOfScan {
		t.Fatalf("%+v", rep)
	}
	var out strings.Builder
	rep.Write(&out, 2.5)
	if !strings.Contains(out.String(), "改行を足しても同期されない") || strings.Contains(out.String(), "改行を 1 つ足す") {
		t.Errorf("wrong repair:\n%s", out.String())
	}
}
