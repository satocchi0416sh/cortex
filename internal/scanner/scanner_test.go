package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const defaultPattern = "*/.serena/memories/*.md"

func writeFile(t *testing.T, root, rel, body string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestScan_selection(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root string)
		want  []string // "<project>|<relPath>"
	}{
		{
			name:  "empty root",
			setup: func(*testing.T, string) {},
			want:  []string{},
		},
		{
			name: "matches across projects in lexical order",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "beta/.serena/memories/b.md", "b")
				writeFile(t, root, "alpha/.serena/memories/a.md", "a")
			},
			want: []string{"alpha|.serena/memories/a.md", "beta|.serena/memories/b.md"},
		},
		{
			name: "excludes other extensions, depths and directories",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "p/.serena/memories/keep.md", "k")
				writeFile(t, root, "p/.serena/memories/note.txt", "x")
				writeFile(t, root, "p/.serena/memories/sub/nested.md", "x")
				writeFile(t, root, "p/.serena/top.md", "x")
				writeFile(t, root, "p/README.md", "x")
				writeFile(t, root, "group/p/.serena/memories/deep.md", "x")
				if err := os.MkdirAll(filepath.Join(root, "p/.serena/memories/dir.md"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"p|.serena/memories/keep.md"},
		},
		{
			name: "skips a dangling symlink",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "p/.serena/memories/keep.md", "k")
				symlink(t, filepath.Join(root, "gone"), filepath.Join(root, "p/.serena/memories/dangling.md"))
			},
			want: []string{"p|.serena/memories/keep.md"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.setup(t, root)
			files, err := Scan(root, defaultPattern)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			got := []string{}
			for _, f := range files {
				got = append(got, f.Project+"|"+f.RelPath)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// ExternalID is the key shared with the state file and Notion, so it must
// depend on the root-relative path only, and ContentHash on the bytes only.
func TestScan_fileFields(t *testing.T) {
	for _, body := range []string{"# hello\n", ""} {
		t.Run("body="+body, func(t *testing.T) {
			root := t.TempDir()
			abs := writeFile(t, root, "proj/.serena/memories/a.md", body)
			files, err := Scan(root+string(os.PathSeparator), defaultPattern)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			if len(files) != 1 {
				t.Fatalf("files = %d, want 1", len(files))
			}
			want := File{
				AbsPath:     abs,
				Project:     "proj",
				RelPath:     ".serena/memories/a.md",
				Filename:    "a.md",
				ExternalID:  sum("proj/.serena/memories/a.md"),
				ContentHash: sum(body),
				Body:        []byte(body),
			}
			if !reflect.DeepEqual(files[0], want) {
				t.Errorf("got  %+v\nwant %+v", files[0], want)
			}
		})
	}
}

// The root is a path, not a pattern: glob characters in it must match literally.
func TestScan_rootWithGlobCharacters(t *testing.T) {
	for _, dir := range []string{"work[1]", "a[b", "st*ar", "why?", `back\slash`} {
		t.Run(dir, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), dir, "root")
			abs := writeFile(t, root, "p/.serena/memories/a.md", "a")
			files, err := Scan(root, defaultPattern)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			if len(files) != 1 || files[0].AbsPath != abs || files[0].Project != "p" {
				t.Errorf("files = %+v, want only %s", files, abs)
			}
		})
	}
}

func TestScan_missingRootIsNotAnError(t *testing.T) {
	files, err := Scan(filepath.Join(t.TempDir(), "absent"), defaultPattern)
	if err != nil || len(files) != 0 {
		t.Errorf("Scan = %v, %v; want no files and no error", files, err)
	}
}

func TestScan_errors(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		setup   func(t *testing.T, root string) (scanRoot string)
		wantIs  error
	}{
		{
			name:    "root cannot be stat-ed",
			pattern: defaultPattern,
			setup: func(t *testing.T, root string) string {
				return filepath.Join(writeFile(t, root, "plain", "x"), "child")
			},
		},
		{
			name:    "malformed pattern",
			pattern: "[",
			setup:   func(_ *testing.T, root string) string { return root },
			wantIs:  filepath.ErrBadPattern,
		},
		{
			name:    "match directly under root has no project",
			pattern: "*.md",
			setup: func(t *testing.T, root string) string {
				writeFile(t, root, "a.md", "a")
				return root
			},
		},
		{
			// One unreadable file fails the whole scan, so a sync never runs
			// on a silently partial file list.
			name:    "unreadable file",
			pattern: defaultPattern,
			setup: func(t *testing.T, root string) string {
				if os.Geteuid() == 0 {
					t.Skip("root ignores file permissions")
				}
				writeFile(t, root, "p/.serena/memories/a.md", "a")
				locked := writeFile(t, root, "p/.serena/memories/b.md", "b")
				if err := os.Chmod(locked, 0o000); err != nil {
					t.Fatal(err)
				}
				return root
			},
			wantIs: fs.ErrPermission,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, err := Scan(tt.setup(t, t.TempDir()), tt.pattern)
			if err == nil {
				t.Fatalf("Scan = %v, want error", files)
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("err = %v, want errors.Is %v", err, tt.wantIs)
			}
			if files != nil {
				t.Errorf("files = %v, want nil", files)
			}
		})
	}
}

func TestTitleFromFilename(t *testing.T) {
	tests := []struct{ in, want string }{
		{"a.md", "a"},
		{"dir/a.md", "a"},
		{"release.v1.2.md", "release.v1.2"},
		{"noext", "noext"},
	}
	for _, tt := range tests {
		if got := TitleFromFilename(tt.in); got != tt.want {
			t.Errorf("TitleFromFilename(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
