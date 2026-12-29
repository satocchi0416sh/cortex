package notion

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/satocchi0416sh/cortex/internal/markdown"
)

// randomBlocks builds a tree of blocks with short, empty and long texts.
func randomBlocks(r *rand.Rand, depth, n int) []map[string]any {
	text := func() []map[string]any {
		n := r.IntN(4)
		if r.IntN(40) == 0 {
			n = 100 + r.IntN(150)
		}
		items := make([]map[string]any, n)
		for i := range items {
			items[i] = map[string]any{"type": "text", "text": map[string]any{"content": strings.Repeat("x", r.IntN(3)*r.IntN(100)*min(1, 4/max(n, 1)))}}
		}
		return items
	}
	out := make([]map[string]any, n)
	for i := range out {
		if r.IntN(8) == 0 {
			rows := make([]map[string]any, 1+r.IntN(12))
			for j := range rows {
				rows[j] = map[string]any{"type": "table_row", "table_row": map[string]any{"cells": []any{text()}}}
			}
			out[i] = map[string]any{"type": "table", "table": map[string]any{"has_column_header": r.IntN(2) == 0, "children": rows}}
			continue
		}
		body := map[string]any{"rich_text": text()}
		if depth < 3 && r.IntN(3) == 0 {
			body["children"] = randomBlocks(r, depth+1, 1+r.IntN(12))
		}
		out[i] = map[string]any{"type": "quote", "quote": body}
	}
	return out
}

// Splitting what has already been split must change nothing: claude-log counts
// the split blocks to find where to resume, and sending splits them again.
func TestSplitAt_twiceIsOnce(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 1000 {
		maxBlocks, maxBytes := 10+r.IntN(60), 2000+r.IntN(3000)
		once, _ := splitAt(randomBlocks(r, 0, 1+r.IntN(4)), 0, maxBlocks, maxBytes)
		twice, _ := splitAt(once, 0, maxBlocks, maxBytes)
		if !reflect.DeepEqual(once, twice) {
			t.Fatalf("case %d (maxBlocks=%d maxBytes=%d): %d blocks, then %d", i, maxBlocks, maxBytes, len(once), len(twice))
		}
	}
}

// With nothing to move up, the remaining blocks must not be copied for every
// block: that is quadratic in the length of the file.
func TestSplitWideBlocks_allocatesLinearly(t *testing.T) {
	blocks := make([]map[string]any, 8000)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "divider", "divider": map[string]any{}}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	SplitWideBlocks(blocks)
	runtime.ReadMemStats(&after)
	// Copying the rest each time takes over 200MB here.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 20 {
		t.Errorf("allocated %dMB for %d blocks", got, len(blocks))
	}
}

// A block takes at most 100 rich text items; the rest of its text must end up
// on the page too.
func TestChunkBlocks_keepsAllRichText(t *testing.T) {
	var sb strings.Builder
	for i := range 80 {
		fmt.Fprintf(&sb, "**b%d;** p%d; ", i, i)
	}
	inline := sb.String()
	for _, tc := range []struct{ name, md, kind string }{
		{"paragraph", inline, "paragraph"},
		{"quote", "> " + inline, "quote"},
		{"bullet with a child", "- " + inline + "\n  - child;", "bulleted_list_item"},
		{"numbered", "1. " + inline, "numbered_list_item"},
		{"to-do", "- [x] " + inline, "to_do"},
		{"code", "```\n" + strings.Repeat("0123456789;", 20_000) + "\n```", "code"},
		{"heading", "# " + inline, "heading_1"},
		{"table cell", "| h |\n|---|\n| " + inline + " |", "table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := markdown.Convert([]byte(tc.md))
			var sent []map[string]any
			for _, c := range ChunkBlocks(blocks) {
				sent = append(sent, c...)
			}
			var check func([]map[string]any)
			check = func(bs []map[string]any) {
				for _, b := range bs {
					texts := []any{bodyOf(b)["rich_text"]}
					cells, _ := bodyOf(b)["cells"].([]any)
					for _, rt := range append(texts, cells...) {
						if items, _ := rt.([]map[string]any); len(items) > 100 {
							t.Errorf("%v has %d rich text items, limit is 100", b["type"], len(items))
						}
					}
					check(childrenOf(b))
				}
			}
			check(sent)
			for _, b := range sent {
				if b["type"] != tc.kind && !strings.Contains(allText([]map[string]any{b}), "child;") {
					t.Errorf("block type = %v, want %s", b["type"], tc.kind)
				}
			}
			got := strings.ReplaceAll(allText(sent), "(continued)", "")
			switch tc.name {
			case "code":
				if want := strings.Repeat("0123456789;", 20_000); got != want {
					t.Errorf("text = %d bytes, want %d", len(got), len(want))
				}
			default:
				for i := range 80 {
					if !strings.Contains(got, fmt.Sprintf("b%d;", i)) || !strings.Contains(got, fmt.Sprintf("p%d;", i)) {
						t.Fatalf("text of item %d is missing", i)
					}
				}
			}
			if again := SplitWideBlocks(sent); !reflect.DeepEqual(again, sent) {
				t.Errorf("not stable: %d blocks, then %d", len(sent), len(again))
			}
			if tc.name == "heading" && len(sent) != 1 {
				t.Errorf("heading became %d blocks, want 1", len(sent))
			}
		})
	}
}
