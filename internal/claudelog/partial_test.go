package claudelog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/satocchi0416sh/cortex/internal/notion"
)

// statefulNotion keeps one claude-log page, so a test can compare what a reader
// sees after a failed run and its retry with the transcript.
type statefulNotion struct {
	mu     sync.Mutex
	pages  int
	blocks []string
	props  map[string]any
	calls  []string

	appends       int
	failAppend    int // 1-based append request to reject; 0: none
	failPagePatch bool
}

func (f *statefulNotion) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body struct {
		Children   []any
		Properties map[string]any
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	add := func() {
		for _, c := range body.Children {
			raw, _ := json.Marshal(c)
			f.blocks = append(f.blocks, string(raw))
		}
	}
	line := r.Method + " " + strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")[0]
	f.calls = append(f.calls, line)
	var resp any = map[string]any{}
	switch line {
	case "GET databases":
		props := map[string]any{}
		for _, p := range notion.ClaudeLogRequiredProperties {
			props[p.Name] = map[string]any{"type": p.Type}
		}
		resp = map[string]any{"id": "db", "properties": props}
	case "POST databases":
		results := []map[string]any{}
		if f.pages > 0 {
			results = append(results, map[string]any{"id": "page"})
		}
		resp = map[string]any{"results": results}
	case "POST pages":
		f.pages++
		f.props = body.Properties
		add()
		resp = map[string]any{"id": "page"}
	case "PATCH blocks":
		f.appends++
		if f.appends == f.failAppend {
			http.Error(w, `{"message":"injected"}`, http.StatusBadRequest)
			return
		}
		add()
	case "PATCH pages":
		if f.failPagePatch {
			http.Error(w, `{"message":"injected"}`, http.StatusBadRequest)
			return
		}
		for k, v := range body.Properties {
			f.props[k] = v
		}
	case "GET pages":
		resp = map[string]any{"properties": f.props}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

type toTestServer struct{ target *url.URL }

func (t toTestServer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = t.target.Scheme, t.target.Host, t.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

type harness struct {
	t                *testing.T
	fake             *statefulNotion
	url              *url.URL
	jsonl, statePath string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fake := &statefulNotion{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return &harness{t, fake, u, filepath.Join(dir, "s.jsonl"), filepath.Join(dir, "state.json")}
}

// write replaces the session with one message per argument, each rendering as a
// heading plus that many paragraphs.
func (h *harness) write(paragraphs ...int) {
	h.t.Helper()
	var b strings.Builder
	for i, n := range paragraphs {
		var text strings.Builder
		for j := range n {
			fmt.Fprintf(&text, "m%d p%d\n\n", i, j)
		}
		raw, _ := json.Marshal(map[string]any{
			"type": "user", "sessionId": "s", "uuid": fmt.Sprintf("u%d", i),
			"message": map[string]any{"content": text.String()},
		})
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(h.jsonl, []byte(b.String()), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// run does one CLI-like sync: fresh client, state reloaded from disk.
func (h *harness) run() error {
	h.t.Helper()
	st, err := LoadState(h.statePath)
	if err != nil {
		h.t.Fatal(err)
	}
	client := notion.NewClient(notion.Options{
		Token: "test-token", DatabaseID: "db", RPS: 1000, Logger: newSilentLogger(),
		HTTPClient: &http.Client{Transport: toTestServer{h.url}},
	})
	_, err = NewRunner(client, "db", h.jsonl, st, newSilentLogger(), false).Run(context.Background())
	return err
}

func (h *harness) mustRun() {
	h.t.Helper()
	if err := h.run(); err != nil {
		h.t.Fatalf("Run: %v", err)
	}
}

func (h *harness) mustFail() {
	h.t.Helper()
	if err := h.run(); err == nil {
		h.t.Fatal("Run succeeded, want the injected failure")
	}
}

// checkPage requires a single page holding the transcript exactly once.
func (h *harness) checkPage() {
	h.t.Helper()
	s, err := ParseSession(h.jsonl, newSilentLogger())
	if err != nil {
		h.t.Fatal(err)
	}
	var want []string
	for _, b := range RenderBlocks(s) {
		raw, _ := json.Marshal(b)
		var v any
		_ = json.Unmarshal(raw, &v)
		raw, _ = json.Marshal(v)
		want = append(want, string(raw))
	}
	if h.fake.pages != 1 {
		h.t.Errorf("pages = %d, want 1", h.fake.pages)
	}
	if !reflect.DeepEqual(h.fake.blocks, want) {
		h.t.Errorf("page has %d blocks, transcript has %d (or order differs)", len(h.fake.blocks), len(want))
	}
}

func repeat(n, paragraphs int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = paragraphs
	}
	return out
}

// An append that fails while the page is being created must be finished by the
// next run, with or without the local state file.
func TestRun_partialCreateIsFinishedNextRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		messages   []int
		failAppend int
		loseState  bool
	}{
		{"cut inside a message", repeat(100, 2), 1, false},
		{"cut at a later request", repeat(100, 2), 2, false},
		{"first message over one request", []int{250, 2}, 1, false},
		{"state lost", repeat(100, 2), 2, true},
		{"state lost, first message over one request", []int{250, 2}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.write(tc.messages...)
			h.fake.failAppend = tc.failAppend
			h.mustFail()
			if tc.loseState {
				if err := os.RemoveAll(h.statePath); err != nil {
					t.Fatal(err)
				}
			}
			h.mustRun()
			h.checkPage()
			h.mustRun() // and nothing is added afterwards
			h.checkPage()
		})
	}
}

// A failure part way through an incremental sync must not make the retry send
// the same blocks twice.
func TestRun_retryAfterFailedAppendDoesNotDuplicate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		added  []int // messages appended after the initial two
		inject func(*statefulNotion)
	}{
		{"second request fails", repeat(100, 2), func(f *statefulNotion) { f.failAppend = 2 }},
		{"message over one request", []int{250}, func(f *statefulNotion) { f.failAppend = 2 }},
		{"cursor update fails", []int{2, 2}, func(f *statefulNotion) { f.failPagePatch = true }},
		{"cursor update fails after several requests", repeat(100, 2), func(f *statefulNotion) { f.failPagePatch = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.write(2, 2)
			h.mustRun()
			h.write(append([]int{2, 2}, tc.added...)...)
			tc.inject(h.fake)
			h.mustFail()
			h.fake.failAppend, h.fake.failPagePatch = 0, false
			h.mustRun()
			h.checkPage()
			if got, want := h.fake.props["Message Count"], map[string]any{"number": float64(2 + len(tc.added))}; !reflect.DeepEqual(got, want) {
				t.Errorf("Message Count on the page = %v, want %v", got, want)
			}
		})
	}
}

// Recording progress must not cost requests on a sync that succeeds.
func TestRun_requestCounts(t *testing.T) {
	h := newHarness(t)
	count := func(messages []int) map[string]int {
		t.Helper()
		h.write(messages...)
		h.fake.calls = nil
		h.mustRun()
		out := map[string]int{}
		for _, c := range h.fake.calls {
			out[c]++
		}
		return out
	}
	lookup := func(writes map[string]int) map[string]int {
		writes["GET databases"] = 2
		writes["POST databases"] = 1
		return writes
	}
	for _, step := range []struct {
		name     string
		messages []int
		want     map[string]int
	}{
		// 300 blocks: POST with 100, two appends, one cursor update.
		{"create", repeat(100, 2), lookup(map[string]int{"POST pages": 1, "PATCH blocks": 2, "PATCH pages": 1})},
		{"no change", repeat(100, 2), lookup(map[string]int{"PATCH pages": 1})},
		{"short append", repeat(101, 2), lookup(map[string]int{"PATCH blocks": 1, "PATCH pages": 1})},
		{"long append", repeat(201, 2), lookup(map[string]int{"PATCH blocks": 3, "PATCH pages": 1})},
	} {
		if got := count(step.messages); !reflect.DeepEqual(got, step.want) {
			t.Errorf("%s: requests = %v, want %v", step.name, got, step.want)
		}
	}
	h.checkPage()
}

// Lists too wide for one block are split when sent, which changes how many
// blocks a message takes; the resume position has to count the split ones.
func TestRun_resumeCountsSplitBlocks(t *testing.T) {
	h := newHarness(t)
	var text strings.Builder
	var want []string
	for i := range 60 {
		fmt.Fprintf(&text, "- item\n")
		for j := range 101 {
			fmt.Fprintf(&text, "  - c%d-%d;\n", i, j)
			want = append(want, fmt.Sprintf("c%d-%d;", i, j))
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"type": "user", "sessionId": "s", "uuid": "u0",
		"message": map[string]any{"content": text.String()},
	})
	if err := os.WriteFile(h.jsonl, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	h.fake.failAppend = 2
	h.mustFail()
	h.mustRun()

	got := regexp.MustCompile(`c\d+-\d+;`).FindAllString(strings.Join(h.fake.blocks, "\n"), -1)
	if h.fake.pages != 1 || !reflect.DeepEqual(got, want) {
		t.Errorf("pages = %d, list entries on the page = %d; want 1 page with %d entries once each, in order",
			h.fake.pages, len(got), len(want))
	}
}

// A page that was deleted and made again (by another machine, say) has its own
// cursor; the one recorded for the old page says nothing about it.
func TestRunner_IgnoresCursorOfAnotherPage(t *testing.T) {
	g := &fakeGateway{findID: "page-new", getPageLastUUIDReturn: "uuid-2"}
	state := newTempState(t)
	state.Set("sess-ext", SessionEntry{PageID: "page-old", LastUUID: "uuid-5", MessageCount: 5})
	res, err := NewRunner(g, "claudelog-db", "testdata/sample_extended.jsonl", state, newSilentLogger(), false).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Updated || res.MessageCount != 3 {
		t.Errorf("result = %+v, want the 3 messages after the new page's cursor", res)
	}
	if entry, _ := state.Get("sess-ext"); entry.PageID != "page-new" || entry.LastUUID != "uuid-5" {
		t.Errorf("state = %+v, want the new page", entry)
	}
}
