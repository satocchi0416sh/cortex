package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/satocchi0416sh/cortex/internal/claudelog"
	"github.com/satocchi0416sh/cortex/internal/markdown"
	"github.com/satocchi0416sh/cortex/internal/notion"
	"github.com/satocchi0416sh/cortex/internal/state"
)

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// MarkdownTargets lists the pages of the markdown sync state, ordered by path.
// pathFilter, when set, keeps the source paths that contain it. scanned holds
// the files the sync picks up now.
func MarkdownTargets(st *state.State, scanned map[string]bool, pathFilter string) []Target {
	var out []Target
	for _, e := range st.Files {
		if !strings.Contains(e.AbsPath, pathFilter) {
			continue
		}
		out = append(out, Target{
			Kind: KindMarkdown, Path: e.AbsPath, PageID: e.PageID, OutOfScan: !scanned[e.AbsPath],
			Expected: func() ([]map[string]any, string) { return markdownExpected(e) },
		})
	}
	slices.SortFunc(out, func(a, b Target) int { return strings.Compare(a.Path, b.Path) })
	return out
}

func markdownExpected(e state.FileEntry) ([]map[string]any, string) {
	if e.PageID == "" {
		return nil, "ページ ID の記録が無い"
	}
	body, err := os.ReadFile(e.AbsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "元ファイルが無い"
	}
	if err != nil {
		return nil, "元ファイルを読めない"
	}
	// The next sync rewrites these pages anyway.
	if e.ContentHash == "" {
		return nil, "前回の書き込みが失敗している（次の同期で書き直される）"
	}
	if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != e.ContentHash {
		return nil, "同期の後に元ファイルが変わった（次の同期で書き直される）"
	}
	return notion.SplitWideBlocks(markdown.Convert(body)), ""
}

// ClaudeLogTargets lists the pages of the claude-log state, ordered by path.
// paths are the session files that exist now.
func ClaudeLogTargets(st *claudelog.State, paths []string, pathFilter string) []Target {
	quiet := slog.New(slog.DiscardHandler)
	files := map[string][]string{} // session ID -> session files
	var others []string
	for _, p := range paths {
		if id := claudelog.SessionIDFromPath(p); st.Sessions[id].PageID != "" {
			files[id] = append(files[id], p)
		} else {
			others = append(others, p)
		}
	}
	// A file is not always named after the session ID inside it, so look into
	// the other files for the sessions that have no file of their name.
	for id := range st.Sessions {
		if len(files[id]) > 0 {
			continue
		}
		for _, p := range others {
			if s, err := claudelog.ParseSession(p, quiet); err == nil {
				files[s.SessionID] = append(files[s.SessionID], p)
			}
		}
		break
	}

	var out []Target
	for id, e := range st.Sessions {
		candidates := files[id]
		path := "session " + id
		if len(candidates) > 0 {
			path = candidates[0]
		}
		if !strings.Contains(path, pathFilter) {
			continue
		}
		out = append(out, Target{
			Kind: KindClaudeLog, Path: path, PageID: e.PageID,
			Expected: func() ([]map[string]any, string) { return claudeLogExpected(e, candidates, quiet) },
		})
	}
	slices.SortFunc(out, func(a, b Target) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// claudeLogExpected takes the first candidate that holds the saved cursor.
func claudeLogExpected(e claudelog.SessionEntry, candidates []string, logger *slog.Logger) ([]map[string]any, string) {
	if e.PageID == "" {
		return nil, "ページ ID の記録が無い"
	}
	if len(candidates) == 0 {
		return nil, "元ファイルが無い"
	}
	reason := "元ファイルを読めない"
	for _, p := range candidates {
		s, err := claudelog.ParseSession(p, logger)
		if err != nil {
			continue
		}
		blocks, err := claudelog.SyncedBlocks(s, e.LastUUID)
		if err != nil {
			reason = "同期した位置が元ファイルに見つからない"
			continue
		}
		return blocks, ""
	}
	return nil, reason
}
