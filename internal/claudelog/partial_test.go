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
