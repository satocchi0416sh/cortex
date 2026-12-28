package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunVerify(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"CORTEX_STATE_FILE", "CORTEX_SCAN_ROOT", "CORTEX_RPS", "CORTEX_CLAUDE_PROJECTS_ROOT"} {
		t.Setenv(k, "")
	}
	t.Setenv("CORTEX_NOTION_TOKEN", "test-token") // keeps the keychain out

	// sha256 of "hello\n"
	const hash = "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"
	note := filepath.Join(home, "note.md")
	for path, body := range map[string]string{
		note: "hello\n",
		filepath.Join(home, ".cortex", "sync_state.json"): `{"files":{"x":{"abs_path":"` + note +
			`","content_hash":"` + hash + `","page_id":"aaaa-bbbb"}}}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var requests []string
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		body := `{"results":[]}`
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	if code := runVerify(context.Background(), []string{"--dry-run"}); code != 0 || len(requests) != 0 {
		t.Fatalf("dry run: exit %d, requests %v", code, requests)
	}
	// The page is empty, so it is a suspect.
	if code := runVerify(context.Background(), nil); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	want := "GET /v1/blocks/aaaa-bbbb/children,GET /v1/pages/aaaa-bbbb"
	if got := strings.Join(requests, ","); got != want {
		t.Errorf("requests %s, want %s", got, want)
	}
	if code := runVerify(context.Background(), []string{"--kind", "nope"}); code != 2 {
		t.Errorf("unknown kind: exit %d", code)
	}
	t.Setenv("CORTEX_STATE_FILE", filepath.Join(home, "shared.json"))
	if code := runVerify(context.Background(), nil); code != 2 {
		t.Errorf("shared state file: exit %d", code)
	}
}
