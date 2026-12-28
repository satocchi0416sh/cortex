package sync

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/satocchi0416sh/cortex/internal/config"
	"github.com/satocchi0416sh/cortex/internal/notion"
	"github.com/satocchi0416sh/cortex/internal/scanner"
	"github.com/satocchi0416sh/cortex/internal/state"
)

const relPath = ".serena/memories/note.md"

type request struct {
	line string // "METHOD /path", without the /v1 prefix
	body map[string]any
}

// fakeNotion answers the endpoints the markdown sync uses.
type fakeNotion struct {
	mu       stdsync.Mutex
	requests []request
	foundID  string            // page returned by the External ID query
	children []string          // block IDs listed under any page
	fail     map[string]string // request line -> only fail when the body contains this
}

func (f *fakeNotion) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req := request{line: r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1")}
	_ = json.NewDecoder(r.Body).Decode(&req.body)
	f.requests = append(f.requests, req)

	if match, ok := f.fail[req.line]; ok {
		raw, _ := json.Marshal(req.body)
		if strings.Contains(string(raw), match) {
			// 400 is not retried by the client, so failures are immediate.
			http.Error(w, `{"message":"injected"}`, http.StatusBadRequest)
			return
		}
	}

	var resp any = map[string]any{}
	switch {
	case req.line == "GET /databases/db":
		resp = map[string]any{"id": "db", "properties": map[string]any{"Name": map[string]any{"type": "title"}}}
	case req.line == "POST /databases/db/query":
		results := []map[string]any{}
		if f.foundID != "" {
			results = append(results, map[string]any{"id": f.foundID})
		}
		resp = map[string]any{"results": results}
	case req.line == "POST /pages":
		resp = map[string]any{"id": "new-page"}
	case r.Method == http.MethodGet && strings.HasSuffix(req.line, "/children"):
		results := []map[string]any{}
		for _, id := range f.children {
			results = append(results, map[string]any{"id": id})
		}
		resp = map[string]any{"results": results}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeNotion) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, r := range f.requests {
		out = append(out, r.line)
	}
	return out
}

func (f *fakeNotion) body(t *testing.T, line string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.line == line {
			raw, err := json.Marshal(r.body)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}
	}
	t.Fatalf("no request %q", line)
	return ""
}

// rewriteTransport sends every request to the test server, so nothing can
// reach the real Notion API.
type rewriteTransport struct{ target *url.URL }

func (t rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = t.target.Scheme, t.target.Host, t.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{
		ScanRoot:    filepath.Join(dir, "root"),
		StateFile:   filepath.Join(dir, "state", "sync_state.json"),
		GlobPattern: "*/.serena/memories/*.md",
	}
}

func newRunner(t *testing.T, cfg *config.Config, f http.Handler) *Runner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	r := New(cfg, logger, false)
	r.client = notion.NewClient(notion.Options{
		Token:      "test-token",
		DatabaseID: "db",
		RPS:        1000,
		Logger:     logger,
		HTTPClient: &http.Client{Transport: rewriteTransport{target}, Timeout: 5 * time.Second},
	})
	return r
}

func writeNote(t *testing.T, cfg *config.Config, project, body string) scanner.File {
	t.Helper()
	path := filepath.Join(cfg.ScanRoot, project, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := scanner.Scan(cfg.ScanRoot, cfg.GlobPattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Project == project {
			return f
		}
	}
	t.Fatalf("project %s not scanned", project)
	return scanner.File{}
}

func seedState(t *testing.T, cfg *config.Config, id string, e state.FileEntry) {
	t.Helper()
	st, err := state.Load(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	st.Set(id, e)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
}

func loadEntry(t *testing.T, cfg *config.Config, id string) (state.FileEntry, bool) {
	t.Helper()
	st, err := state.Load(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	return st.Get(id)
}

type counts struct{ Created, Updated, Skipped, Failed, Total int }

func countsOf(r *Result) counts {
	return counts{r.Created, r.Updated, r.Skipped, r.Failed, r.Total}
}

func TestRun_paths(t *testing.T) {
	const (
		oldHash = "old-hash"
		current = "" // seed with the file's current hash
	)
	replace := func(id string) []string {
		return []string{
			"GET /blocks/" + id + "/children",
			"DELETE /blocks/b1",
			"DELETE /blocks/b2",
			"PATCH /blocks/" + id + "/children",
			"PATCH /pages/" + id,
		}
	}
	type seed struct{ hash, pageID string }

	tests := []struct {
		name       string
		seed       *seed // nil: not in state
		foundID    string
		fail       string // request line answered with 400
		wantAction string
		want       counts
		wantCalls  []string
		wantPageID string // page recorded in state; "": state must be unchanged
		unsynced   bool   // recorded with an empty hash instead of the current one
	}{
		{
			name:       "new file is created",
			wantAction: "create",
			want:       counts{Created: 1, Total: 1},
			wantCalls:  []string{"GET /databases/db", "POST /pages"},
			wantPageID: "new-page",
		},
		{
			name:       "unchanged file is skipped without API calls",
			seed:       &seed{current, "p1"},
			wantAction: "skip",
			want:       counts{Skipped: 1, Total: 1},
			wantCalls:  []string{},
		},
		{
			name:       "changed file replaces the known page",
			seed:       &seed{oldHash, "p1"},
			wantAction: "update",
			want:       counts{Updated: 1, Total: 1},
			wantCalls:  replace("p1"),
			wantPageID: "p1",
		},
		{
			name:       "missing page ID is looked up even if the hash matches",
			seed:       &seed{current, ""},
			foundID:    "p2",
			wantAction: "update",
			want:       counts{Updated: 1, Total: 1},
			wantCalls:  append([]string{"GET /databases/db", "POST /databases/db/query"}, replace("p2")...),
			wantPageID: "p2",
		},
		{
			name:       "missing page ID with no match creates",
			seed:       &seed{oldHash, ""},
			wantAction: "update",
			want:       counts{Created: 1, Total: 1},
			wantCalls:  []string{"GET /databases/db", "POST /databases/db/query", "POST /pages"},
			wantPageID: "new-page",
		},
		{
			name:       "create failure records nothing",
			fail:       "POST /pages",
			wantAction: "create",
			want:       counts{Failed: 1, Total: 1},
			wantCalls:  []string{"GET /databases/db", "POST /pages"},
		},
		{
			name:       "lookup failure does not fall through to create",
			seed:       &seed{oldHash, ""},
			fail:       "POST /databases/db/query",
			wantAction: "update",
			want:       counts{Failed: 1, Total: 1},
			wantCalls:  []string{"GET /databases/db", "POST /databases/db/query"},
		},
		{
			name:       "create-on-update failure keeps the old entry",
			seed:       &seed{oldHash, ""},
			fail:       "POST /pages",
			wantAction: "update",
			want:       counts{Failed: 1, Total: 1},
			wantCalls:  []string{"GET /databases/db", "POST /databases/db/query", "POST /pages"},
		},
		{
			name:       "append failure clears the hash for retry",
			seed:       &seed{oldHash, "p1"},
			fail:       "PATCH /blocks/p1/children",
			wantAction: "update",
			want:       counts{Failed: 1, Total: 1},
			wantCalls:  replace("p1")[:4],
			wantPageID: "p1",
			unsynced:   true,
		},
		{
			name:       "property update failure clears the hash for retry",
			seed:       &seed{oldHash, "p1"},
			fail:       "PATCH /pages/p1",
			wantAction: "update",
			want:       counts{Failed: 1, Total: 1},
			wantCalls:  replace("p1"),
			wantPageID: "p1",
			unsynced:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			file := writeNote(t, cfg, "proj", "# title\n\nbody text\n")
			var seeded state.FileEntry
			if tt.seed != nil {
				hash := tt.seed.hash
				if hash == current {
					hash = file.ContentHash
				}
				seeded = state.FileEntry{ContentHash: hash, PageID: tt.seed.pageID}
				seedState(t, cfg, file.ExternalID, seeded)
			}
			fake := &fakeNotion{foundID: tt.foundID, children: []string{"b1", "b2"}}
			if tt.fail != "" {
				fake.fail = map[string]string{tt.fail: ""}
			}

			res, err := newRunner(t, cfg, fake).Run(context.Background())
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := countsOf(res); got != tt.want {
				t.Errorf("counts = %+v, want %+v", got, tt.want)
			}
			wantPlan := []PlanItem{{
				Action:     tt.wantAction,
				ExternalID: file.ExternalID,
				Project:    "proj",
				RelPath:    relPath,
				Filename:   "note.md",
			}}
			if !reflect.DeepEqual(res.Plan, wantPlan) {
				t.Errorf("plan = %+v, want %+v", res.Plan, wantPlan)
			}
			if got := fake.lines(); !reflect.DeepEqual(got, tt.wantCalls) {
				t.Errorf("calls = %q, want %q", got, tt.wantCalls)
			}

			entry, ok := loadEntry(t, cfg, file.ExternalID)
			if tt.wantPageID == "" {
				if ok != (tt.seed != nil) || entry != seeded {
					t.Errorf("entry = %+v (present=%v), want unchanged %+v", entry, ok, seeded)
				}
				return
			}
			if tt.unsynced {
				if want := (state.FileEntry{AbsPath: file.AbsPath, Project: "proj", RelPath: relPath, Filename: "note.md", PageID: tt.wantPageID}); entry != want {
					t.Errorf("entry = %+v, want %+v", entry, want)
				}
				return
			}
			if entry.LastSynced.IsZero() {
				t.Error("LastSynced not set")
			}
			entry.LastSynced = time.Time{}
			want := state.FileEntry{
				AbsPath:     file.AbsPath,
				Project:     "proj",
				RelPath:     relPath,
				Filename:    "note.md",
				ContentHash: file.ContentHash,
				PageID:      tt.wantPageID,
			}
			if entry != want {
				t.Errorf("entry = %+v, want %+v", entry, want)
			}
		})
	}
}

func TestRun_sendsContentAndProperties(t *testing.T) {
	for _, tc := range []struct {
		name, pageID, blocksLine, propsLine string
	}{
		{"create", "", "POST /pages", "POST /pages"},
		{"update", "p1", "PATCH /blocks/p1/children", "PATCH /pages/p1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			file := writeNote(t, cfg, "proj", "distinctiveword\n")
			if tc.pageID != "" {
				seedState(t, cfg, file.ExternalID, state.FileEntry{ContentHash: "old", PageID: tc.pageID})
			}
			fake := &fakeNotion{}
			if _, err := newRunner(t, cfg, fake).Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if body := fake.body(t, tc.blocksLine); !strings.Contains(body, "distinctiveword") {
				t.Errorf("content not sent: %s", body)
			}

			var sent struct {
				Properties map[string]struct {
					Title    []struct{ Text struct{ Content string } }
					RichText []struct{ Text struct{ Content string } } `json:"rich_text"`
				}
			}
			if err := json.Unmarshal([]byte(fake.body(t, tc.propsLine)), &sent); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for name, p := range sent.Properties {
				for _, v := range append(p.Title, p.RichText...) {
					got[name] += v.Text.Content
				}
			}
			want := map[string]string{
				"Name":         "note",
				"External ID":  file.ExternalID,
				"Project":      "proj",
				"File Path":    relPath,
				"Content Hash": file.ContentHash,
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("properties = %v, want %v", got, want)
			}
		})
	}
}

// A failing file must not stop the others, and the successful ones must be
// saved so the next run only retries the failure.
func TestRun_partialFailureThenRetry(t *testing.T) {
	cfg := testConfig(t)
	a := writeNote(t, cfg, "a", "alpha body")
	b := writeNote(t, cfg, "b", "brokenword")
	c := writeNote(t, cfg, "c", "gamma body")
	fake := &fakeNotion{fail: map[string]string{"POST /pages": "brokenword"}}
	runner := newRunner(t, cfg, fake)

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := countsOf(res), (counts{Created: 2, Failed: 1, Total: 3}); got != want {
		t.Errorf("first run = %+v, want %+v", got, want)
	}
	for _, f := range []struct {
		file  scanner.File
		saved bool
	}{{a, true}, {b, false}, {c, true}} {
		if _, ok := loadEntry(t, cfg, f.file.ExternalID); ok != f.saved {
			t.Errorf("project %s saved = %v, want %v", f.file.Project, ok, f.saved)
		}
	}

	fake.fail = nil
	res, err = runner.Run(context.Background())
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if got, want := countsOf(res), (counts{Created: 1, Skipped: 2, Total: 3}); got != want {
		t.Errorf("second run = %+v, want %+v", got, want)
	}
}

func TestRun_dryRunPlansWithoutWriting(t *testing.T) {
	cfg := testConfig(t)
	writeNote(t, cfg, "a-new", "n")
	changed := writeNote(t, cfg, "b-changed", "c")
	same := writeNote(t, cfg, "c-same", "s")
	seedState(t, cfg, changed.ExternalID, state.FileEntry{ContentHash: "old", PageID: "p1"})
	seedState(t, cfg, same.ExternalID, state.FileEntry{ContentHash: same.ContentHash, PageID: "p2"})
	before, err := os.ReadFile(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}

	// New leaves client nil in dry-run mode: any API call would panic.
	runner := New(cfg, slog.New(slog.DiscardHandler), true)
	if runner.client != nil {
		t.Fatal("dry run must not build a Notion client")
	}
	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := countsOf(res), (counts{Created: 1, Updated: 1, Skipped: 1, Total: 3}); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
	var actions []string
	for _, p := range res.Plan {
		actions = append(actions, p.Project+"="+p.Action)
	}
	if want := []string{"a-new=create", "b-changed=update", "c-same=skip"}; !reflect.DeepEqual(actions, want) {
		t.Errorf("plan = %q, want %q", actions, want)
	}
	after, err := os.ReadFile(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("dry run modified the state file")
	}
}

func TestRun_abortsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, cfg *config.Config)
		wantErr string
	}{
		{
			name: "corrupt state",
			setup: func(t *testing.T, cfg *config.Config) {
				writeNote(t, cfg, "proj", "x")
				if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfg.StateFile, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "load state:",
		},
		{
			name:    "scan error",
			setup:   func(_ *testing.T, cfg *config.Config) { cfg.ScanRoot, cfg.GlobPattern = os.TempDir(), "[" },
			wantErr: "scan:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			tc.setup(t, cfg)
			fake := &fakeNotion{}
			res, err := newRunner(t, cfg, fake).Run(context.Background())
			if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) || res != nil {
				t.Errorf("Run = %v, %v; want nil result and %q error", res, err, tc.wantErr)
			}
			if got := fake.lines(); len(got) != 0 {
				t.Errorf("unexpected calls %q", got)
			}
		})
	}
}

// Pages already exist in Notion when the save fails, so the caller still gets
// the result along with the error.
func TestRun_saveFailureReturnsResultAndError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	cfg := testConfig(t)
	writeNote(t, cfg, "proj", "x")
	dir := filepath.Dir(cfg.StateFile)
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	res, err := newRunner(t, cfg, &fakeNotion{}).Run(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "save state:") {
		t.Fatalf("err = %v, want save state error", err)
	}
	if res == nil || res.Created != 1 {
		t.Errorf("result = %+v, want Created=1", res)
	}
}

// A run can be killed at any point, so a created page must be in the state file
// before the next file is sent.
func TestRun_savesEachCreatedPage(t *testing.T) {
	long := strings.Repeat("line\n\n", 150) // needs an append after the create
	for _, tc := range []struct {
		name   string
		seed   bool // in state without a page ID: the create-on-update path
		body   string
		fail   string // request line answered with 400
		wantID string
	}{
		{name: "created", body: "a", wantID: "new-page"},
		{name: "created on update", seed: true, body: "a", wantID: "new-page"},
		{name: "partly created", body: long, fail: "PATCH /blocks/new-page/children", wantID: "new-page"},
		{name: "partly created on update", seed: true, body: long, fail: "PATCH /blocks/new-page/children", wantID: "new-page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			first := writeNote(t, cfg, "a", tc.body)
			writeNote(t, cfg, "b", "b")
			if tc.seed {
				seedState(t, cfg, first.ExternalID, state.FileEntry{ContentHash: "old"})
			}
			fake := &fakeNotion{}
			if tc.fail != "" {
				fake.fail = map[string]string{tc.fail: ""}
			}
			posts, saved := 0, state.FileEntry{}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/pages" {
					if posts++; posts == 2 {
						saved, _ = loadEntry(t, cfg, first.ExternalID)
					}
				}
				fake.ServeHTTP(w, r)
			})
			if _, err := newRunner(t, cfg, handler).Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if posts != 2 || saved.PageID != tc.wantID {
				t.Errorf("posts = %d, entry of the first file at the second = %+v, want page %q", posts, saved, tc.wantID)
			}
		})
	}
}

// A run killed while the rest of a long page is being appended must already
// know the page, so the next run rewrites it instead of creating another.
func TestRun_savesPageBeforeAppending(t *testing.T) {
	for _, seed := range []bool{false, true} { // true: the create-on-update path
		cfg := testConfig(t)
		file := writeNote(t, cfg, "proj", strings.Repeat("line\n\n", 150))
		if seed {
			seedState(t, cfg, file.ExternalID, state.FileEntry{ContentHash: "old"})
		}
		fake := &fakeNotion{}
		appends, saved := 0, state.FileEntry{}
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch && r.URL.Path == "/v1/blocks/new-page/children" {
				appends++
				saved, _ = loadEntry(t, cfg, file.ExternalID)
			}
			fake.ServeHTTP(w, r)
		})
		if _, err := newRunner(t, cfg, handler).Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if appends != 1 || saved.PageID != "new-page" || saved.ContentHash != "" {
			t.Errorf("seed=%v: appends = %d, entry during the append = %+v, want new-page with no hash", seed, appends, saved)
		}
		if done, _ := loadEntry(t, cfg, file.ExternalID); done.ContentHash != file.ContentHash {
			t.Errorf("seed=%v: entry after the run = %+v, want the file's hash", seed, done)
		}
	}
}
