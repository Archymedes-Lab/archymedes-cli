//go:build !windows

package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

// fakeRipgrep puts an `rg` on PATH that prints n matching lines (and never stops when n is 0), so
// the ripgrep path is tested on a machine without ripgrep.
func fakeRipgrep(t *testing.T, n int) {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf("#!/bin/sh\ni=0\nwhile [ $i -lt %d ]; do i=$((i+1)); echo \"./src/a.go:$i:match\"; done\n[ %d -eq 0 ] && exit 1\nexit 0\n", n, n)
	if n < 0 {
		body = "#!/bin/sh\nwhile true; do echo './src/a.go:1:match'; done\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "rg"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// What grep_files says about a search: every line when they fit, the true number left out when
// they do not, "over" when it stopped counting, and nothing when there is no match.
func TestGrepSaysHowManyLinesThereReallyWere(t *testing.T) {
	_, tools := setup(t, map[string]string{"src/a.go": "x\n"})
	cases := []struct {
		found       int
		lines       int
		note        string
		matchesData int
	}{
		{0, 0, "", 0},
		{3, 3, "", 3},
		{100, 100, "", 100},
		{101, 100, "[1 more lines;", 101},
		{4321, 100, "[4221 more lines;", 4321},
		{-1, 100, "[over 19900 more lines;", grepCounted}, // a search with no end is stopped, not waited for
	}
	for _, tc := range cases {
		fakeRipgrep(t, tc.found)
		r := call(t, tools["grep_files"], tool.Args{"query": "match"})
		if r.IsError {
			t.Fatalf("%d found: %s", tc.found, r.Content)
		}
		if tc.found == 0 {
			if !strings.HasPrefix(r.Content, "No matches") {
				t.Fatalf("no match: %q", r.Content)
			}
			continue
		}
		shown := strings.Count(r.Content, "src/a.go:")
		if shown != tc.lines || r.Data["matches"] != tc.matchesData {
			t.Fatalf("%d found: %d lines shown, matches %v", tc.found, shown, r.Data["matches"])
		}
		if strings.Contains(r.Content, "./src") {
			t.Fatalf("%d found: paths keep their ./ prefix", tc.found)
		}
		if tc.note == "" && strings.Contains(r.Content, "more lines") || tc.note != "" && !strings.Contains(r.Content, tc.note) {
			t.Fatalf("%d found: want note %q in …%q", tc.found, tc.note, r.Content[max(0, len(r.Content)-90):])
		}
	}
}
