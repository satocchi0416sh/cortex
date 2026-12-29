package notion

import (
	"encoding/json"
	"maps"
	"slices"
)

// Notion rejects a request whose children arrays exceed 100 entries at any
// level, that carries more than 1000 blocks counting nested ones, or whose
// body is over 500KB.
const (
	blocksPerRequest      = 100
	totalBlocksPerRequest = 1000
	// Left under 500KB for the parent and properties sent along on create.
	bytesPerRequest  = 450_000
	richTextPerBlock = 100
	// Children of children is as deep as one request goes.
	maxLevel = 2
)

// continued is the title of the second and later blocks of a split one.
var continued = []map[string]any{
	{"type": "text", "text": map[string]any{"content": "(continued)"}},
}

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

// SplitWideBlocks reshapes blocks that one request cannot carry, keeping the
// content and its order. A block with too much text, too many children, descendants or bytes
// becomes consecutive blocks of the same type sharing them out. Children nested
// too deep, and the siblings after them, move up to follow their parent. Input
// blocks are not modified. ChunkBlocks applies it, and applying it again
// changes nothing, so callers that count blocks can split them first.
func SplitWideBlocks(blocks []map[string]any) []map[string]any {
	// Everything fits at the top level, so nothing is left over.
	out, _ := splitAt(blocks, 0, totalBlocksPerRequest, bytesPerRequest)
	return out
}

// splitAt reshapes blocks to be sent at the given nesting level, each within
// maxBlocks blocks and maxBytes. It stops at the first block that cannot sit at
// that level and returns it and the rest as up, for the level above.
func splitAt(blocks []map[string]any, level, maxBlocks, maxBytes int) (out, up []map[string]any) {
	out = make([]map[string]any, 0, len(blocks))
	for len(blocks) > 0 {
		b := blocks[0]
		// A table needs a level below it for its rows.
		if level > maxLevel || (level == maxLevel && b["type"] == "table") {
			return out, blocks
		}
		parts, moved := splitBlock(b, level, maxBlocks, maxBytes)
		out = append(out, parts...)
		blocks = blocks[1:]
		if len(moved) > 0 {
			blocks = slices.Concat(moved, blocks)
		}
	}
	return out, nil
}

// splitBlock splits one block; up holds the descendants that have to follow it
// at its own level. Only a single table row or rich text item over maxBytes is
// left as it is.
func splitBlock(b map[string]any, level, maxBlocks, maxBytes int) (out, up []map[string]any) {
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
	textLimit := maxBytes
	if len(children) > 0 {
		textLimit = maxBytes / 2
	}
	if text, _ := body["rich_text"].([]map[string]any); len(text) > richTextPerBlock || (len(text) > 0 && jsonSize(text) > textLimit) {
		parts := pack(text, richTextPerBlock, len(text), textLimit-1000) // room for the block around it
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
		return append(out, b), nil
	}

	bare := maps.Clone(body)
	delete(bare, "children")
	overhead := jsonSize(with(bare))
	if _, ok := body["rich_text"]; ok {
		// The children are packed for the longer of the two titles, or a
		// continuation could be too large and split again the next time.
		cont := maps.Clone(bare)
		cont["rich_text"] = continued
		overhead = max(overhead, jsonSize(with(cont)))
	}
	budget := maxBytes - overhead
	kids, up := splitAt(children, level+1, maxBlocks-1, budget)
	if len(kids) == 0 {
		return append(out, with(bare)), up
	}

	parts := pack(kids, blocksPerRequest, maxBlocks-1, budget)
	// A continued table repeats its header row.
	var header []map[string]any
	if has, _ := body["has_column_header"].(bool); has && len(parts) > 1 {
		header, kids = kids[:1:1], kids[1:]
		parts = pack(kids, blocksPerRequest-1, maxBlocks-2, budget-jsonSize(header[0]))
	}
	for i, part := range parts {
		partBody := maps.Clone(body)
		partBody["children"] = append(header[:len(header):len(header)], part...)
		if _, ok := body["rich_text"]; ok && i > 0 {
			partBody["rich_text"] = continued
		}
		out = append(out, with(partBody))
	}
	return out, up
}

// pack groups items in order, each group within maxLen items, maxBlocks blocks
// counting nested ones and maxBytes, unless a single item is larger than that.
func pack(items []map[string]any, maxLen, maxBlocks, maxBytes int) [][]map[string]any {
	var out [][]map[string]any
	start, blocks, size := 0, 0, 0
	for i, item := range items {
		n, bytes := countBlocks(item), jsonSize(item)
		if i > start && (i-start == maxLen || blocks+n > maxBlocks || size+bytes > maxBytes) {
			out = append(out, items[start:i:i])
			start, blocks, size = i, 0, 0
		}
		blocks, size = blocks+n, size+bytes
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
