package notion

import "maps"

// Notion rejects a request whose children arrays exceed 100 entries at any
// level, or that carries more than 1000 blocks counting nested ones.
const (
	blocksPerRequest      = 100
	totalBlocksPerRequest = 1000
)

func ChunkBlocks(blocks []map[string]any) [][]map[string]any {
	var out [][]map[string]any
	var chunk []map[string]any
	total := 0
	for _, b := range SplitWideBlocks(blocks) {
		n := countBlocks(b)
		if len(chunk) == blocksPerRequest || (len(chunk) > 0 && total+n > totalBlocksPerRequest) {
			out = append(out, chunk)
			chunk, total = nil, 0
		}
		chunk = append(chunk, b)
		total += n
	}
	if len(chunk) > 0 {
		out = append(out, chunk)
	}
	return out
}

// SplitWideBlocks replaces each block holding more children than one request
// accepts with consecutive blocks of the same type sharing them out in order.
// Input blocks are not modified. ChunkBlocks applies it, and applying it again
// changes nothing, so callers that count blocks can split them first.
func SplitWideBlocks(blocks []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		kind, _ := b["type"].(string)
		body, _ := b[kind].(map[string]any)
		children, _ := body["children"].([]map[string]any)
		if len(children) == 0 {
			out = append(out, b)
			continue
		}
		children = SplitWideBlocks(children)

		// A continued table repeats its header row.
		var header []map[string]any
		if has, _ := body["has_column_header"].(bool); has && len(children) > blocksPerRequest {
			header, children = children[:1:1], children[1:]
		}
		size := blocksPerRequest - len(header)
		for start := 0; start < len(children); start += size {
			part := children[start:min(start+size, len(children))]
			partBody := maps.Clone(body)
			partBody["children"] = append(header, part...)
			if _, ok := body["rich_text"]; ok && start > 0 {
				partBody["rich_text"] = []map[string]any{
					{"type": "text", "text": map[string]any{"content": "(continued)"}},
				}
			}
			partBlock := maps.Clone(b)
			partBlock[kind] = partBody
			out = append(out, partBlock)
		}
	}
	return out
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
