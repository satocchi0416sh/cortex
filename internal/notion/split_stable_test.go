package notion

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

// randomBlocks builds a tree of blocks with short, empty and long texts.
func randomBlocks(r *rand.Rand, depth, n int) []map[string]any {
	text := func() []map[string]any {
		items := make([]map[string]any, r.IntN(4))
		for i := range items {
			items[i] = map[string]any{"type": "text", "text": map[string]any{"content": strings.Repeat("x", r.IntN(3)*r.IntN(100))}}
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
