package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	stdsync "sync"
	"testing"

	"github.com/satocchi0416sh/cortex/internal/state"
)

// statefulNotion keeps page contents, so a test can check what a reader of the
// page would see after a failed run and its retry.
type statefulNotion struct {
	mu          stdsync.Mutex
	pages       map[string][]fakeBlock
	nextID      int
	failAppends bool
}

type fakeBlock struct{ id, raw string }

func (f *statefulNotion) add(page string, children []any) {
	for _, c := range children {
		raw, _ := json.Marshal(c)
		f.nextID++
		f.pages[page] = append(f.pages[page], fakeBlock{fmt.Sprintf("b%d", f.nextID), string(raw)})
	}
}

func (f *statefulNotion) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body struct{ Children []any }
	_ = json.NewDecoder(r.Body).Decode(&body)
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	var resp any = map[string]any{}
	switch {
	case r.Method == http.MethodGet && parts[0] == "databases":
		resp = map[string]any{"id": "db", "properties": map[string]any{"Name": map[string]any{"type": "title"}}}
	case r.Method == http.MethodPost && parts[0] == "pages":
		id := fmt.Sprintf("page-%d", len(f.pages)+1)
		f.pages[id] = []fakeBlock{}
		f.add(id, body.Children)
		resp = map[string]any{"id": id}
	case r.Method == http.MethodPatch && parts[0] == "blocks":
		if f.failAppends {
			http.Error(w, `{"message":"injected"}`, http.StatusBadRequest)
			return
		}
		f.add(parts[1], body.Children)
	case r.Method == http.MethodGet && parts[0] == "blocks":
		results := []map[string]any{}
		for _, b := range f.pages[parts[1]] {
			results = append(results, map[string]any{"id": b.id})
		}
		resp = map[string]any{"results": results}
	case r.Method == http.MethodDelete && parts[0] == "blocks":
		for page, blocks := range f.pages {
			for i, b := range blocks {
				if b.id == parts[1] {
					f.pages[page] = append(blocks[:i:i], blocks[i+1:]...)
				}
			}
		}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// contents returns the block JSON of every page, without block IDs.
func (f *statefulNotion) contents() map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]string{}
	for page, blocks := range f.pages {
		out[page] = []string{}
		for _, b := range blocks {
			out[page] = append(out[page], b.raw)
		}
	}
	return out
}

func paragraphs(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %d\n\n", prefix, i)
	}
	return b.String()
}

func runOnce(t *testing.T, r *Runner, want counts) {
	t.Helper()
	res, err := r.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := countsOf(res); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

func checkPage(t *testing.T, f *statefulNotion, lines int, prefix string) {
	t.Helper()
	pages := f.contents()
	if len(pages) != 1 {
		t.Fatalf("pages = %d, want 1", len(pages))
	}
	got := pages["page-1"]
	if len(got) != lines {
		t.Fatalf("blocks = %d, want %d", len(got), lines)
	}
	for i, raw := range got {
		var block struct {
			Paragraph struct {
				RichText []struct{ Text struct{ Content string } } `json:"rich_text"`
			}
		}
		if err := json.Unmarshal([]byte(raw), &block); err != nil {
			t.Fatal(err)
		}
		text := ""
		for _, span := range block.Paragraph.RichText {
			text += span.Text.Content
		}
		if want := fmt.Sprintf("%s %d", prefix, i); text != want {
			t.Fatalf("block %d = %q, want %q", i, text, want)
		}
	}
}

// A create that fails after POST /pages has already made the page. The retry
// must finish that page instead of creating another one.
func TestRun_retryAfterPartialCreateReusesPage(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed bool // in state without a page ID: the create-on-update path
		want counts
	}{
		{"create", false, counts{Failed: 1, Total: 1}},
		{"create on update", true, counts{Failed: 1, Total: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			file := writeNote(t, cfg, "proj", paragraphs("line", 250))
			if tc.seed {
				seedState(t, cfg, file.ExternalID, state.FileEntry{ContentHash: "old"})
			}
			fake := &statefulNotion{pages: map[string][]fakeBlock{}, failAppends: true}
			runner := newRunner(t, cfg, fake)

			runOnce(t, runner, tc.want)
			runOnce(t, runner, tc.want) // still failing: no second page
			if n := len(fake.contents()); n != 1 {
				t.Errorf("pages while failing = %d, want 1", n)
			}

			fake.failAppends = false
			runOnce(t, runner, counts{Updated: 1, Total: 1})
			checkPage(t, fake, 250, "line")
			runOnce(t, runner, counts{Skipped: 1, Total: 1})
		})
	}
}

// A failed update leaves the page emptied. Reverting the file to the last
// synced content must still rewrite the page.
func TestRun_revertAfterFailedUpdateRestoresPage(t *testing.T) {
	cfg := testConfig(t)
	writeNote(t, cfg, "proj", paragraphs("alpha", 3))
	fake := &statefulNotion{pages: map[string][]fakeBlock{}}
	runner := newRunner(t, cfg, fake)
	runOnce(t, runner, counts{Created: 1, Total: 1})

	writeNote(t, cfg, "proj", paragraphs("beta", 3))
	fake.failAppends = true
	runOnce(t, runner, counts{Failed: 1, Total: 1})
	if got, want := fake.contents(), map[string][]string{"page-1": {}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after failed update = %v, want the page emptied", got)
	}

	writeNote(t, cfg, "proj", paragraphs("alpha", 3))
	fake.failAppends = false
	runOnce(t, runner, counts{Updated: 1, Total: 1})
	checkPage(t, fake, 3, "alpha")
	runOnce(t, runner, counts{Skipped: 1, Total: 1})
}
