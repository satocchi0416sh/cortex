package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/satocchi0416sh/cortex/internal/claudelog"
	"github.com/satocchi0416sh/cortex/internal/config"
	"github.com/satocchi0416sh/cortex/internal/launchd"
	"github.com/satocchi0416sh/cortex/internal/scanner"
	"github.com/satocchi0416sh/cortex/internal/state"
	"github.com/satocchi0416sh/cortex/internal/verify"
)

const verifyUsage = `cortex-sync verify — 同期済みの Notion ページに欠けがないか調べる（読み取りのみ）

state にあるページごとに、元ファイルから作られるはずの最上位ブロックが
ページにこの順で揃っているかを調べる。手で足したブロックは無視する。
入れ子の中や表のセルは比べない。

要求の回数: 1 ページにつき最上位ブロック 100 個ごとに GET 1 回。欠けの疑いがある
ページは GET がもう 1 回。約 1,600 ページは全部 100 ブロック以下なら 1,600 回で、
既定の 2.5 回/秒なら約 11 分（平均 3 回なら 4,800 回、約 32 分）。
実際の回数は --dry-run で Notion に接続せず見積もれる。
定期同期と同時に動くと 429 が返り、待ってから送り直すので延びる。

終了コード: 0 = 調べた範囲で欠けなし（--limit の残りは件数を表示） / 1 = 欠けの疑い・確認できなかったページあり / 2 = 引数や設定の誤り

Flags:
`

func runVerify(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("cortex-sync verify", flag.ContinueOnError)
	var (
		kind, path, stateFile, logStateFile, configPath string
		limit                                           int
		rps                                             float64
		dryRun                                          bool
	)
	fs.StringVar(&kind, "kind", "all", "all | markdown | claude-log")
	fs.IntVar(&limit, "limit", 0, "比べるページを種類ごとに先頭 N 件にする（0 = 全部）")
	fs.StringVar(&path, "path", "", "元ファイルのパスにこの文字列を含むページだけ調べる")
	fs.Float64Var(&rps, "rps", 0, "1 秒あたりの要求数（既定は CORTEX_RPS か 2.5）")
	fs.BoolVar(&dryRun, "dry-run", false, "対象と要求の回数を数えるだけで Notion に接続しない")
	fs.StringVar(&stateFile, "state-file", "", "markdown の state（既定 ~/.cortex/sync_state.json）")
	fs.StringVar(&logStateFile, "claudelog-state-file", "", "claude-log の state（既定 ~/.cortex/claudelog_state.json）")
	fs.StringVar(&configPath, "config", "", "path to yaml/json config file")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), verifyUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	doMarkdown := kind == "all" || kind == verify.KindMarkdown
	doClaudeLog := kind == "all" || kind == verify.KindClaudeLog
	if (!doMarkdown && !doClaudeLog) || limit < 0 || rps < 0 || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}

	// Loaded as dry runs: verify needs no database ID.
	cfg, err := config.Load(config.Flags{ConfigPath: configPath, DryRun: true})
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	// A state_file from the environment or the config file applies to both
	// syncs, and one file cannot be read as both.
	sharedStateFile := cfg.StateFile
	if stateFile != "" {
		cfg.StateFile = stateFile
	}
	if rps > 0 {
		cfg.RPS = rps
	}
	slog.SetDefault(newLogger(cfg.LogFormat, false))

	var targets []verify.Target
	if doMarkdown {
		st, err := state.Load(cfg.StateFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify:", err)
			return 2
		}
		fmt.Printf("markdown state: %s（%d 件）\n", cfg.StateFile, len(st.Files))
		root := cfg.ScanRoot
		if os.Getenv("CORTEX_SCAN_ROOT") == "" && configPath == "" {
			// The launchd job may have been installed with another root.
			if paths, err := launchd.DefaultPaths(); err == nil {
				if w, err := readExistingWrapper(paths.WrapperPath); err == nil && w.ScanRoot != "" {
					root = w.ScanRoot
				}
			}
		}
		files, err := scanner.Scan(root, cfg.GlobPattern)
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify:", err)
			return 2
		}
		scanned := map[string]bool{}
		for _, f := range files {
			scanned[f.AbsPath] = true
		}
		targets = append(targets, verify.MarkdownTargets(st, scanned, path)...)
	}
	if doClaudeLog {
		logCfg, err := config.LoadForClaudeLog(config.Flags{ConfigPath: configPath, StateFile: logStateFile, DryRun: true})
		if err != nil {
			fmt.Fprintln(os.Stderr, "config error:", err)
			return 2
		}
		if doMarkdown && logStateFile == "" && logCfg.StateFile == sharedStateFile {
			fmt.Fprintln(os.Stderr, "verify: 両方の state が同じファイルになる。--claudelog-state-file か --kind を指定する")
			return 2
		}
		root := logCfg.ClaudeProjectsRoot
		if os.Getenv("CORTEX_CLAUDE_PROJECTS_ROOT") == "" {
			// The launchd job may have been installed with another root.
			if paths, err := launchd.DefaultPaths(); err == nil {
				if w, err := readExistingClaudeLogWrapper(paths.ClaudeLogWrapperPath); err == nil && w.ClaudeProjectsRoot != "" {
					root = w.ClaudeProjectsRoot
				}
			}
		}
		st, err := claudelog.LoadState(logCfg.StateFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify:", err)
			return 2
		}
		files, err := claudelog.LocateAllJSONLs(root)
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify:", err)
			return 2
		}
		fmt.Printf("claude-log state: %s（%d 件）\n", logCfg.StateFile, len(st.Sessions))
		targets = append(targets, verify.ClaudeLogTargets(st, files, path)...)
	}

	var gateway verify.Gateway
	if !dryRun {
		token := cfg.NotionToken
		if token == "" {
			token, _ = keychainGet()
		}
		if token == "" {
			fmt.Fprintln(os.Stderr, "verify: missing Notion token (set CORTEX_NOTION_TOKEN or run `cortex-sync init`)")
			return 2
		}
		gateway = newNotionClient(token, "", cfg.RPS, slog.LevelError)
	}

	report := verify.Run(ctx, gateway, targets, verify.Options{Limit: limit, DryRun: dryRun, Progress: func(done, total int) {
		fmt.Fprintf(os.Stderr, "verify: %d/%d\n", done, total)
	}})
	report.Write(os.Stdout, cfg.RPS)
	if !report.OK() {
		return 1
	}
	return 0
}
