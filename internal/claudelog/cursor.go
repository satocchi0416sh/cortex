package claudelog

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/satocchi0416sh/cortex/internal/notion"
)

// The cursor stored in "Last UUID" and in the state file is the UUID of the
// last message that is completely on the page. While a send is unfinished it
// gets a "#<n>" suffix: n more blocks follow that message on the page. A
// message can be longer than one append request, and the UUID is empty when
// not even the first message is complete.

// transcript is a session's blocks plus where each message ends in them.
type transcript struct {
	messages []Message
	blocks   []map[string]any
	ends     []int // ends[i]: number of blocks up to and including messages[i]
}

func newTranscript(s *Session) transcript {
	t := transcript{messages: s.Messages}
	for _, m := range s.Messages {
		// Split here, not only when sending, so positions count the blocks
		// that end up on the page.
		t.blocks = append(t.blocks, notion.SplitWideBlocks(RenderBlocks(&Session{Messages: []Message{m}}))...)
		t.ends = append(t.ends, len(t.blocks))
	}
	return t
}

// cursorAt returns the cursor and the complete message count for a page that
// holds the first sent blocks.
func (t transcript) cursorAt(sent int) (string, int) {
	if n := len(t.messages); sent >= len(t.blocks) {
		return t.messages[n-1].UUID, n
	}
	uuid, base, count := "", 0, 0
	for i, end := range t.ends {
		if end > sent {
			break
		}
		count = i + 1
		if t.messages[i].UUID != "" {
			uuid, base = t.messages[i].UUID, end
		}
	}
	if sent > base {
		uuid += "#" + strconv.Itoa(sent-base)
	}
	return uuid, count
}

// resume resolves a cursor to the number of blocks already on the page and the
// index of the first message that is not completely there.
func (r *Runner) resume(session *Session, t transcript, cursor string) (sent, start int, err error) {
	uuid, extra, partial := strings.Cut(cursor, "#")
	if !partial || uuid != "" {
		if start, err = r.locateCursorMessage(session, uuid); err != nil {
			return 0, 0, err
		}
		sent = t.ends[start-1]
	}
	if partial {
		n, convErr := strconv.Atoi(extra)
		if convErr != nil || n < 0 || sent+n > len(t.blocks) {
			return 0, 0, fmt.Errorf("cursor stale: %q does not fit the jsonl (blocks=%d); delete the Notion page and re-run: %w",
				cursor, len(t.blocks), ErrCursorStale)
		}
		sent += n
	}
	return sent, start, nil
}

// push appends t.blocks[sent:] one request at a time and saves the cursor after
// each, so a retry resumes after the last request that succeeded.
func (r *Runner) push(ctx context.Context, t transcript, sessionID, pageID string, sent int) error {
	start := sent
	for _, chunk := range notion.ChunkBlocks(t.blocks[sent:]) {
		if err := r.gateway.AppendNewChildren(ctx, pageID, chunk); err != nil {
			// Mirror the progress to the page too, for a run without this
			// state file. Best effort: the state file is already up to date.
			if sent > start {
				uuid, count := t.cursorAt(sent)
				now := r.now().UTC()
				if perr := r.gateway.UpdateClaudeLogCursorProperties(ctx, pageID, uuid, count, now, now); perr != nil {
					r.logger.Warn("failed to record partial progress in Notion",
						"session_id", sessionID, "page_id", pageID, "err", perr)
				}
			}
			return fmt.Errorf("append new children: %w", err)
		}
		sent += len(chunk)
		if err := r.saveCursor(t, sessionID, pageID, sent); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) saveCursor(t transcript, sessionID, pageID string, sent int) error {
	if r.state == nil {
		return nil
	}
	uuid, count := t.cursorAt(sent)
	r.state.Set(sessionID, SessionEntry{
		PageID:       pageID,
		LastUUID:     uuid,
		MessageCount: count,
		LastSynced:   r.now().UTC(),
	})
	if err := r.state.Save(); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	return nil
}

// SyncedBlocks returns the blocks a page is expected to hold when its saved
// cursor is cursor: everything up to that position, as the sync splits it.
// Messages written to the JSONL since then are not included.
func SyncedBlocks(s *Session, cursor string) ([]map[string]any, error) {
	t := newTranscript(s)
	sent, _, err := (&Runner{}).resume(s, t, cursor)
	if err != nil {
		return nil, err
	}
	return t.blocks[:sent], nil
}
