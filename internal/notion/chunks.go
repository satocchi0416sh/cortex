package notion

import (
	"encoding/json"
	"maps"
)

// Notion rejects a request whose children arrays exceed 100 entries at any
// level, that carries more than 1000 blocks counting nested ones, or whose
// body is over 500KB.
const (
	blocksPerRequest      = 100
	totalBlocksPerRequest = 1000
	// Left under 500KB for the parent and properties sent along on create.
	bytesPerRequest = 450_000
)

func ChunkBlocks(blocks []map[string]any) [][]map[string]any {
	var out [][]map[string]any
	var chunk []map[string]any
	total, size := 0, 0
	for _, b := range SplitWideBlocks(blocks) {
		n, bytes := countBlocks(b), jsonSize(b)
		if len(chunk) == blocksPerRequest || (len(chunk) > 0 && (total+n > totalBlocksPerRequest || size+bytes > bytesPerRequest)) {
			out = append(out, chunk)
			chunk, total, size = nil, 0, 0
		}
		chunk = append(chunk, b)
		total, size = total+n, size+bytes
	}
	if len(chunk) > 0 {
		out = append(out, chunk)
	}
	return out
}

// SplitWideBlocks replaces each block too large for one request, by its number
// of children or by its size, with consecutive blocks of the same type sharing
// out the content in order. Input blocks are not modified. ChunkBlocks applies
// it, and applying it again changes nothing, so callers that count blocks can
// split them first.
func SplitWideBlocks(blocks []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, splitBlock(b, bytesPerRequest)...)
	}
	return out
}

// splitBlock splits b into blocks of at most maxBytes each. Only a single
// table row or rich text item over the limit is left as it is.
func splitBlock(b map[string]any, maxBytes int) []map[string]any {
	kind, _ := b["type"].(string)
	body, _ := b[kind].(map[string]any)
	children, _ := body["children"].([]map[string]any)
	with := func(body map[string]any) map[string]any {
		nb := maps.Clone(b)
		nb[kind] = body
		return nb
	}

	// Text too long for one block goes into blocks ahead of the one that keeps
	// the children, which get the other half of the budget.
	var out []map[string]any
	textLimit := maxBytes
	if len(children) > 0 {
		textLimit = maxBytes / 2
	}
	if text, _ := body["rich_text"].([]map[string]any); len(text) > 0 && jsonSize(text) > textLimit {
		parts := pack(text, len(text), textLimit-1000) // room for the block around it
		for _, part := range parts[:len(parts)-1] {
			head := maps.Clone(body)
			delete(head, "children")
			head["rich_text"] = part
			out = append(out, with(head))
		}
		body = maps.Clone(body)
		body["rich_text"] = parts[len(parts)-1]
		b = with(body)
	}
	if len(children) == 0 {
		return append(out, b)
	}

	bare := maps.Clone(body)
	delete(bare, "children")
	budget := maxBytes - jsonSize(with(bare))
	var kids []map[string]any
	for _, c := range children {
		kids = append(kids, splitBlock(c, budget)...)
	}

	parts := pack(kids, blocksPerRequest, budget)
	// A continued table repeats its header row.
	var header []map[string]any
	if has, _ := body["has_column_header"].(bool); has && len(parts) > 1 {
		header, kids = kids[:1:1], kids[1:]
		parts = pack(kids, blocksPerRequest-1, budget-jsonSize(header[0]))
	}
	for i, part := range parts {
		partBody := maps.Clone(body)
		partBody["children"] = append(header[:len(header):len(header)], part...)
		if _, ok := body["rich_text"]; ok && i > 0 {
			partBody["rich_text"] = []map[string]any{
				{"type": "text", "text": map[string]any{"content": "(continued)"}},
			}
		}
		out = append(out, with(partBody))
	}
	return out
}

// pack groups items in order, each group within maxLen items and maxBytes
// unless a single item is larger than that.
func pack(items []map[string]any, maxLen, maxBytes int) [][]map[string]any {
	var out [][]map[string]any
	start, size := 0, 0
	for i, item := range items {
		n := jsonSize(item)
		if i > start && (i-start == maxLen || size+n > maxBytes) {
			out = append(out, items[start:i:i])
			start, size = i, 0
		}
		size += n
	}
	return append(out, items[start:])
}

// jsonSize is the number of bytes v takes in a request, separator included.
func jsonSize(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return 0 // the request itself will report it
	}
	return len(raw) + 1
}

func countBlocks(b map[string]any) int {
	kind, _ := b["type"].(string)
	body, _ := b[kind].(map[string]any)
	children, _ := body["children"].([]map[string]any)
	n := 1
	for _, c := range children {
		n += countBlocks(c)
	}
	return n
}
