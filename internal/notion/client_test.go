package notion

import (
	"context"
	"net/http"
	"testing"
)

// A 5xx can come back after the request was applied, so requests that add
// something each time must not be resent. 429 and 529 mean it was not applied.
func TestClientDo_retries(t *testing.T) {
	createPage := func(c *Client) error { return c.do(context.Background(), "POST", "/pages", map[string]any{}, nil) }
	appendChildren := func(c *Client) error {
		return c.AppendChildren(context.Background(), "p", []map[string]any{})
	}
	for _, tc := range []struct {
		name    string
		call    func(*Client) error
		status  int
		resends bool
	}{
		{"create, 500", createPage, 500, false},
		{"create, 504", createPage, 504, false},
		{"append, 502", appendChildren, 502, false},
		{"append, 503", appendChildren, 503, false},
		{"create, 429", createPage, 429, true},
		{"create, 529", createPage, 529, true},
		{"append, 429", appendChildren, 429, true},
		{"append, 529", appendChildren, 529, true},
		{"query, 500", func(c *Client) error {
			return c.do(context.Background(), "POST", "/databases/db/query", map[string]any{}, nil)
		}, 500, true},
		{"page update, 502", func(c *Client) error {
			return c.UpdatePageProperties(context.Background(), "p", Properties{})
		}, 502, true},
		{"delete, 503", func(c *Client) error { return c.DeleteBlock(context.Background(), "b") }, 503, true},
		{"list, 500", func(c *Client) error {
			_, err := c.ListChildIDs(context.Background(), "p")
			return err
		}, 500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c, _ := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if calls == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(`{}`))
			})
			err := tc.call(c)
			want := 1
			if tc.resends {
				want = 2
			}
			if calls != want || (err == nil) != tc.resends {
				t.Errorf("calls = %d, err = %v; want %d calls, resend = %v", calls, err, want, tc.resends)
			}
		})
	}
}
