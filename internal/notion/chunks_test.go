package notion

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/satocchi0416sh/cortex/internal/markdown"
)

func bodyOf(b map[string]any) map[string]any {
	return b[b["type"].(string)].(map[string]any)
}

func childrenOf(b map[string]any) []map[string]any {
	c, _ := bodyOf(b)["children"].([]map[string]any)
	return c
}

// leafTexts lists the text of every block in document order.
func leafTexts(blocks []map[string]any) []string {
	var out []string
	for _, b := range blocks {
		if rt, ok := bodyOf(b)["rich_text"].([]map[string]any); ok && len(rt) > 0 {
			out = append(out, rt[0]["text"].(map[string]any)["content"].(string))
		}
		out = append(out, leafTexts(childrenOf(b))...)
	}
	return out
}

func assertWithinLimits(t *testing.T, chunks [][]map[string]any) {
	t.Helper()
	var check func(blocks []map[string]any) int
	check = func(blocks []map[string]any) int {
		if len(blocks) > 100 {
			t.Errorf("children array has %d entries, limit is 100", len(blocks))
		}
		n := len(blocks)
		for _, b := range blocks {
			n += check(childrenOf(b))
		}
		return n
	}
	for i, c := range chunks {
		if n := check(c); n > 1000 {
			t.Errorf("request %d has %d blocks, limit is 1000", i, n)
		}
	}
}

func TestChunkBlocks_nestedChildren(t *testing.T) {
	for _, tc := range []struct {
		children  int
		wantItems int
	}{{100, 1}, {101, 2}, {106, 2}, {250, 3}} {
		t.Run(fmt.Sprint(tc.children), func(t *testing.T) {
			var md strings.Builder
			md.WriteString("- parent\n")
			var want []string
			for i := range tc.children {
				fmt.Fprintf(&md, "  - c%d\n", i)
				want = append(want, fmt.Sprintf("c%d", i))
			}
			blocks := markdown.Convert([]byte(md.String()))

			chunks := ChunkBlocks(blocks)
			assertWithinLimits(t, chunks)
			if len(chunks) != 1 || len(chunks[0]) != tc.wantItems {
				t.Fatalf("got %d chunks, first has %d items; want 1 chunk of %d", len(chunks), len(chunks[0]), tc.wantItems)
			}
			var got []string
			for _, s := range leafTexts(chunks[0]) {
				if s != "parent" && s != "(continued)" {
					got = append(got, s)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("children lost or reordered: got %d, want %d", len(got), len(want))
			}
			if n := len(childrenOf(blocks[0])); n != tc.children {
				t.Errorf("input was modified: %d children, want %d", n, tc.children)
			}
		})
	}
}

func TestChunkBlocks_longTableRepeatsHeader(t *testing.T) {
	md := "| h |\n|---|\n" + strings.Repeat("| x |\n", 150)
	chunks := ChunkBlocks(markdown.Convert([]byte(md)))
	assertWithinLimits(t, chunks)
	if len(chunks) != 1 || len(chunks[0]) != 2 {
		t.Fatalf("want 1 chunk with 2 tables, got %v chunks", len(chunks))
	}
	first, second := childrenOf(chunks[0][0]), childrenOf(chunks[0][1])
	if len(first)+len(second) != 152 {
		t.Errorf("rows = %d + %d, want 150 rows and 2 headers", len(first), len(second))
	}
	if !reflect.DeepEqual(first[0], second[0]) {
		t.Error("second table does not start with the header row")
	}
}

func TestChunkBlocks_totalPerRequest(t *testing.T) {
	md := strings.Repeat("- p\n"+strings.Repeat("  - c\n", 50), 60)
	chunks := ChunkBlocks(markdown.Convert([]byte(md)))
	assertWithinLimits(t, chunks)
	n := 0
	for _, c := range chunks {
		n += len(leafTexts(c))
	}
	if n != 60*51 {
		t.Errorf("blocks = %d, want %d", n, 60*51)
	}
}

func TestCreatePage_emptyFileSendsChildrenArray(t *testing.T) {
	for _, name := range []string{"page", "claude-log"} {
		t.Run(name, func(t *testing.T) {
			var children json.RawMessage
			c, _ := newFakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					var body map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					children = body["children"]
				}
				fmt.Fprint(w, `{"id":"p1"}`)
			})
			var err error
			if name == "page" {
				_, err = c.CreatePage(context.Background(), Properties{}, nil)
			} else {
				_, err = c.CreatePageClaudeLog(context.Background(), "db", ClaudeLogProperties{}, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(children) != "[]" {
				t.Errorf("children = %s, want []", children)
			}
		})
	}
}
