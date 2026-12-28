package notion

import (
	"context"
	"encoding/json"
	"strings"
)

// TopBlock is what is needed to recognise a block that is already on a page.
type TopBlock struct {
	Type string
	Text string // plain text of the block's own rich_text, children excluded
}

// ListTopBlocks returns the top-level blocks of a page, one GET per 100 blocks.
func (c *Client) ListTopBlocks(ctx context.Context, pageID string) ([]TopBlock, error) {
	var out []TopBlock
	cursor := ""
	for {
		path := "/blocks/" + pageID + "/children?page_size=100"
		if cursor != "" {
			path += "&start_cursor=" + cursor
		}
		var resp struct {
			Results    []map[string]json.RawMessage `json:"results"`
			NextCursor string                       `json:"next_cursor"`
			HasMore    bool                         `json:"has_more"`
		}
		if err := c.do(ctx, "GET", path, nil, &resp); err != nil {
			return nil, err
		}
		for _, raw := range resp.Results {
			var b TopBlock
			if err := json.Unmarshal(raw["type"], &b.Type); err != nil {
				return nil, err
			}
			var body struct {
				RichText []struct {
					PlainText string `json:"plain_text"`
					Text      struct {
						Content string `json:"content"`
					} `json:"text"`
				} `json:"rich_text"`
			}
			if v, ok := raw[b.Type]; ok {
				if err := json.Unmarshal(v, &body); err != nil {
					return nil, err
				}
			}
			var text strings.Builder
			for _, rt := range body.RichText {
				if rt.PlainText != "" {
					text.WriteString(rt.PlainText)
				} else {
					text.WriteString(rt.Text.Content)
				}
			}
			b.Text = text.String()
			out = append(out, b)
		}
		if !resp.HasMore {
			return out, nil
		}
		cursor = resp.NextCursor
	}
}

// PageInfo is a page's address and whether it has been moved to the trash.
type PageInfo struct {
	URL     string `json:"url"`
	InTrash bool   `json:"in_trash"`
}

func (c *Client) GetPageInfo(ctx context.Context, pageID string) (PageInfo, error) {
	var info PageInfo
	err := c.do(ctx, "GET", "/pages/"+pageID, nil, &info)
	return info, err
}
