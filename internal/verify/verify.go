// Package verify looks for synced Notion pages that lack part of their source.
// It only reads: the state files, the source files and, with GET, Notion.
//
// A page is compared by its top-level blocks. The old failures lose whole
// append requests, which carry top-level blocks only, and nested children travel
// with their parent. The expected blocks have to appear on the page in order;
// anything else on the page (notes added by hand, blocks sent twice) is ignored.
// Comparing counts would let added blocks hide a gap, and comparing the last
// block would miss a gap that later appends buried in the middle. Both need the
// same requests as this, because Notion has no call that returns a count.
package verify

import (
	"context"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/satocchi0416sh/cortex/internal/notion"
)

const (
	KindMarkdown  = "markdown"
	KindClaudeLog = "claude-log"
)

// maxConsecutiveFailures stops a run that cannot succeed (bad token, no
// network) before it repeats the same error for every page.
const maxConsecutiveFailures = 10

// Target is one page recorded in a state file.
type Target struct {
	Kind   string
	Path   string // source file, or a description when there is none
	PageID string
	// Expected builds the blocks the page should hold. A non-empty reason
	// means the page cannot be compared.
	Expected func() (blocks []map[string]any, reason string)
}

// Gateway is the read-only part of notion.Client.
type Gateway interface {
	ListTopBlocks(ctx context.Context, pageID string) ([]notion.TopBlock, error)
	GetPageInfo(ctx context.Context, pageID string) (notion.PageInfo, error)
}

type Options struct {
	Limit  int  // compare at most this many pages; 0 means all
	DryRun bool // count pages and requests without calling Notion
	// Progress, when set, is called every 100 targets: a full run takes minutes.
	Progress func(done, total int)
}

type Suspect struct {
	Target
	Expected, Found, OnPage int
	URL                     string
	OnlyToggles             bool // nothing but tool toggles is missing and the page has none
}

type Failure struct {
	Target
	Err error
}

type Report struct {
	Complete   int
	Suspects   []Suspect
	Failures   []Failure
	Skipped    map[string]int // reason -> pages that could not be compared
	NotChecked int            // left over after the run stopped early
	DryRun     bool
	Pages      int // dry run: pages that would be compared
	Requests   int // dry run: GETs needed, if pages hold no extra blocks
}

// Run compares the targets in order. gw may be nil on a dry run.
func Run(ctx context.Context, gw Gateway, targets []Target, opts Options) Report {
	rep := Report{Skipped: map[string]int{}, DryRun: opts.DryRun}
	compared, failing := 0, 0
	for i, t := range targets {
		if opts.Progress != nil && !opts.DryRun && i > 0 && i%100 == 0 {
			opts.Progress(i, len(targets))
		}
		if opts.Limit > 0 && compared == opts.Limit {
			break
		}
		if ctx.Err() != nil || failing == maxConsecutiveFailures {
			rep.NotChecked = len(targets) - i
			break
		}
		blocks, reason := t.Expected()
		if reason != "" {
			rep.Skipped[reason]++
			continue
		}
		compared++
		if opts.DryRun {
			rep.Pages++
			if len(blocks) > 0 {
				rep.Requests += (len(blocks) + 99) / 100
			}
			continue
		}
		if len(blocks) == 0 {
			rep.Complete++
			continue
		}
		actual, err := gw.ListTopBlocks(ctx, t.PageID)
		if err != nil {
			rep.Failures = append(rep.Failures, Failure{t, err})
			failing++
			continue
		}
		failing = 0
		found, onlyToggles := match(blocks, actual)
		if found == len(blocks) {
			rep.Complete++
			continue
		}
		info, err := gw.GetPageInfo(ctx, t.PageID)
		switch {
		case err == nil && info.InTrash:
			rep.Skipped["Notion のページがゴミ箱にある"]++
			continue
		case err != nil || info.URL == "":
			info.URL = "https://www.notion.so/" + strings.ReplaceAll(t.PageID, "-", "")
		}
		rep.Suspects = append(rep.Suspects, Suspect{
			Target: t, Expected: len(blocks), Found: found, OnPage: len(actual),
			URL: info.URL, OnlyToggles: onlyToggles,
		})
	}
	return rep
}

// match returns how many expected blocks are on the page in order (the longest
// common subsequence), and whether tool toggles alone account for the rest.
func match(expected []map[string]any, actual []notion.TopBlock) (found int, onlyToggles bool) {
	want := make([]string, len(expected))
	var wantRest, gotRest []string
	for i, b := range expected {
		want[i] = expectedKey(b)
		if b["type"] != "toggle" {
			wantRest = append(wantRest, want[i])
		}
	}
	got := make([]string, len(actual))
	hasToggle := false
	for i, b := range actual {
		got[i] = key(b.Type, b.Text)
		if b.Type == "toggle" {
			hasToggle = true
		} else {
			gotRest = append(gotRest, got[i])
		}
	}
	found = lcs(want, got)
	onlyToggles = found < len(want) && !hasToggle && lcs(wantRest, gotRest) == len(wantRest)
	return found, onlyToggles
}

func expectedKey(b map[string]any) string {
	kind, _ := b["type"].(string)
	body, _ := b[kind].(map[string]any)
	items, _ := body["rich_text"].([]map[string]any)
	var text strings.Builder
	for _, item := range items {
		obj, _ := item["text"].(map[string]any)
		content, _ := obj["content"].(string)
		text.WriteString(content)
	}
	return key(kind, text.String())
}

// key ignores white space, so that trimming on Notion's side is not a gap.
func key(kind, text string) string {
	return kind + "\x00" + strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

func lcs(a, b []string) int {
	// The common head and tail need no table; a complete page is all head.
	n := 0
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b, n = a[1:], b[1:], n+1
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b, n = a[:len(a)-1], b[:len(b)-1], n+1
	}
	row := make([]int, len(b)+1)
	for _, x := range a {
		diag := 0
		for j, y := range b {
			up := row[j+1]
			if x == y {
				row[j+1] = diag + 1
			} else {
				row[j+1] = max(up, row[j])
			}
			diag = up
		}
	}
	return n + row[len(b)]
}

// OK reports that nothing is suspect and every page could be asked about.
func (r Report) OK() bool {
	return len(r.Suspects) == 0 && len(r.Failures) == 0 && r.NotChecked == 0
}

// Write prints the report. It never prints block text.
func (r Report) Write(w io.Writer, rps float64) {
	if r.DryRun {
		fmt.Fprintf(w, "比べるページ: %d\n", r.Pages)
		fmt.Fprintf(w, "要求の回数: %d 回以上（%.4g 回/秒で約 %.1f 分以上）\n", r.Requests, rps, float64(r.Requests)/rps/60)
	} else {
		fmt.Fprintf(w, "欠けなし: %d / 欠けの疑い: %d / 確認できなかった: %d\n",
			r.Complete, len(r.Suspects), len(r.Failures)+r.NotChecked)
	}
	skipped := 0
	for _, n := range r.Skipped {
		skipped += n
	}
	fmt.Fprintf(w, "比べられない: %d\n", skipped)
	for _, reason := range sortedKeys(r.Skipped) {
		fmt.Fprintf(w, "  %s: %d\n", reason, r.Skipped[reason])
	}

	kinds := map[string]bool{}
	if len(r.Suspects) > 0 {
		fmt.Fprintln(w, "\n欠けの疑い（数は最上位ブロック）:")
		for _, s := range r.Suspects {
			kinds[s.Kind] = true
			fmt.Fprintf(w, "- [%s] %s\n  あるはず %d / 見つかった %d / ページ全体 %d\n  %s\n",
				s.Kind, s.Path, s.Expected, s.Found, s.OnPage, s.URL)
			if s.OnlyToggles {
				fmt.Fprintln(w, "  足りないのは tool の折りたたみだけ（折りたたみ導入前の版で作ったページの可能性）")
			}
		}
	}
	if len(r.Failures) > 0 {
		fmt.Fprintln(w, "\n確認できなかった:")
		for _, f := range r.Failures {
			fmt.Fprintf(w, "- [%s] %s\n  %v\n", f.Kind, f.Path, f.Err)
		}
	}
	if r.NotChecked > 0 {
		fmt.Fprintf(w, "\n途中で停止（中断、または %d 回続けて失敗）。未確認の残り %d 件\n", maxConsecutiveFailures, r.NotChecked)
	}
	if len(r.Suspects) > 0 {
		fmt.Fprintln(w, "\n直し方（新版の cortex-sync を入れてから。ページに手で足した内容は消えるので先に退避）:")
		if kinds[KindMarkdown] {
			fmt.Fprintln(w, "  markdown: 元ファイルの末尾に改行を 1 つ足す → 次の同期が本文を書き直す")
		}
		if kinds[KindClaudeLog] {
			fmt.Fprintln(w, "  claude-log: Notion でそのページを削除 → 次の claude-log --all が全文で作り直す")
		}
	}
}
