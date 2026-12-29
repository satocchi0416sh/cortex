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

// One request nests at most two levels of children, and a table takes one of
// them for its rows.
func assertWithinLimits(t *testing.T, chunks [][]map[string]any) {
	t.Helper()
	var check func(blocks []map[string]any, level int) int
	check = func(blocks []map[string]any, level int) int {
		if len(blocks) > 100 {
			t.Errorf("children array has %d entries, limit is 100", len(blocks))
		}
		n := len(blocks)
		for _, b := range blocks {
			if level > 2 {
				t.Errorf("%v nested %d levels deep, limit is 2", b["type"], level)
			}
			if b["type"] == "table" && len(childrenOf(b)) == 0 {
				t.Errorf("table without rows at level %d", level)
			}
			if c, ok := bodyOf(b)["children"].([]map[string]any); ok && len(c) == 0 {
				t.Errorf("%v has an empty children array", b["type"])
			}
			n += check(childrenOf(b), level+1)
		}
		return n
	}
	for i, c := range chunks {
		if n := check(c, 0); n > 1000 {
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

// Notion rejects a request body over 500KB.
const notionRequestBytes = 500_000

func assertWithinBytes(t *testing.T, chunks [][]map[string]any) {
	t.Helper()
	for i, c := range chunks {
		raw, err := json.Marshal(map[string]any{"children": c})
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > notionRequestBytes {
			t.Errorf("request %d is %d bytes, limit is %d", i, len(raw), notionRequestBytes)
		}
	}
}

func allText(blocks []map[string]any) string {
	var sb strings.Builder
	for _, b := range blocks {
		if rt, ok := bodyOf(b)["rich_text"].([]map[string]any); ok {
			for _, r := range rt {
				sb.WriteString(r["text"].(map[string]any)["content"].(string))
			}
		}
		if cells, ok := bodyOf(b)["cells"].([]any); ok {
			for _, cell := range cells {
				for _, r := range cell.([]map[string]any) {
					sb.WriteString(r["text"].(map[string]any)["content"].(string))
				}
			}
		}
		sb.WriteString(allText(childrenOf(b)))
	}
	return sb.String()
}

func TestChunkBlocks_requestBytes(t *testing.T) {
	long := strings.Repeat("あ", 6000)
	for _, tc := range []struct {
		name, md  string
		wantCount int // top-level blocks sent; 0: any
	}{
		{"many large blocks", strings.Repeat(long+"\n\n", 90), 90},
		{"one block over the limit", "```\n" + strings.Repeat("あ", 190_000) + "\n```\n", 0},
		{"large table", "| h |\n|---|\n" + strings.Repeat("| "+long+" |\n", 90), 0},
		{"large children", "- p\n" + strings.Repeat("  - "+long+"\n", 90), 0},
		{"large text and children", "- " + strings.Repeat("**あ** い ", 45) + "\n" + strings.Repeat("  - "+long+"\n", 90), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := markdown.Convert([]byte(tc.md))
			chunks := ChunkBlocks(blocks)
			assertWithinLimits(t, chunks)
			assertWithinBytes(t, chunks)
			var sent []map[string]any
			for _, c := range chunks {
				sent = append(sent, c...)
			}
			if tc.wantCount != 0 && len(sent) != tc.wantCount {
				t.Errorf("blocks = %d, want %d", len(sent), tc.wantCount)
			}
			// Header rows and "(continued)" titles are the only additions.
			strip := strings.NewReplacer("(continued)", "", "h", "")
			if got, want := strip.Replace(allText(sent)), strip.Replace(allText(blocks)); got != want {
				t.Errorf("text changed: %d bytes, want %d", len(got), len(want))
			}
			// Callers count blocks after splitting, so splitting again is a no-op.
			if again := SplitWideBlocks(sent); !reflect.DeepEqual(again, sent) {
				t.Errorf("not stable: %d blocks, then %d", len(sent), len(again))
			}
		})
	}
}

func TestChunkBlocks_depthAndTotalInOneBlock(t *testing.T) {
	table := func(indent string, rows int) string {
		var sb strings.Builder
		sb.WriteString(indent + "| HDR |\n" + indent + "|---|\n")
		for i := range rows {
			fmt.Fprintf(&sb, "%s| r%d; |\n", indent, i)
		}
		return sb.String()
	}
	var quotes strings.Builder
	for i := range 30 {
		fmt.Fprintf(&quotes, "> > q%d;\n> >\n", i)
		for j := range 50 {
			fmt.Fprintf(&quotes, "> > - i%d-%d;\n", i, j)
		}
		quotes.WriteString("> \n")
	}
	for _, tc := range []struct{ name, md string }{
		{"table in a quoted quote", "> > before;\n> >\n" + table("> > ", 3) + "> >\n> > - after;\n> \n> - last;\n\nend;\n"},
		{"quotes four deep", "> a;\n> > b;\n> > > c;\n> > > > d;\n> > > > > e;\n"},
		{"table in a quote in a list item", "- item;\n\n  > quoted;\n  >\n" + table("  > ", 3) + "\n  tail;\n\n- next;\n"},
		{"long table in a list item", "- item;\n\n" + table("  ", 1200) + "\n  - child;\n"},
		{"long table in a nested list item", "- a;\n  - b;\n\n" + table("    ", 1200)},
		{"many blocks under one quote", quotes.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := markdown.Convert([]byte(tc.md))
			chunks := ChunkBlocks(blocks)
			assertWithinLimits(t, chunks)
			assertWithinBytes(t, chunks)
			var sent []map[string]any
			for _, c := range chunks {
				sent = append(sent, c...)
			}
			// Same text in the same order; header rows and "(continued)"
			// titles are the only additions.
			strip := strings.NewReplacer("(continued)", "", "HDR", "")
			if got, want := strip.Replace(allText(sent)), strip.Replace(allText(blocks)); got != want {
				t.Errorf("text changed:\n got %.300q\nwant %.300q", got, want)
			}
			if again := SplitWideBlocks(sent); !reflect.DeepEqual(again, sent) {
				t.Errorf("not stable: %d blocks, then %d", len(sent), len(again))
			}
			if !reflect.DeepEqual(blocks, markdown.Convert([]byte(tc.md))) {
				t.Error("input was modified")
			}
		})
	}
}
