package tools

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

var continueWith = regexp.MustCompile(`Continue with offset (\d+)\.\]$`)

// Invariants of a long read, over files of short lines, long lines, multi-byte text and one huge
// line: no result is over the loop's limit for one result (so the loop never cuts a hole in it),
// every result is whole lines and valid UTF-8, and following "Continue with offset N" to the end
// returns every line of the file exactly once, in order.
func TestALongReadStopsOnALineAndContinuesToTheEnd(t *testing.T) {
	files := map[string]string{}
	var short, wide, unicode strings.Builder
	for i := range 6000 {
		fmt.Fprintf(&short, "line %d of a long file\n", i)
		fmt.Fprintf(&wide, "%d %s\n", i, strings.Repeat("w", 900))
		fmt.Fprintf(&unicode, "%d %s\n", i, strings.Repeat("日本語", 40))
	}
	files["short.txt"], files["wide.txt"], files["unicode.txt"] = short.String(), wide.String(), unicode.String()
	files["minified.js"] = "var a=1;\n" + strings.Repeat("x=é;", 100_000) + "\nend\n"
	_, tools := setup(t, files)
	for name, content := range files {
		want := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
		seen, offset := 0, 1
		for reads := 0; ; reads++ {
			if reads > len(want) {
				t.Fatalf("%s: reading never reached the end", name)
			}
			r := call(t, tools["read_file"], tool.Args{"path": name, "offset": float64(offset)})
			if r.IsError {
				t.Fatalf("%s at %d: %s", name, offset, r.Content)
			}
			if len(r.Content) > 40_000 {
				t.Fatalf("%s at %d: %d characters, over the loop's 40,000 for one result", name, offset, len(r.Content))
			}
			if !utf8.ValidString(r.Content) {
				t.Fatalf("%s at %d: invalid UTF-8", name, offset)
			}
			for _, line := range strings.Split(r.Content, "\n") {
				number, text, ok := strings.Cut(line, "\t")
				n, err := strconv.Atoi(number)
				if !ok || err != nil {
					continue // the header or the continuation note
				}
				if n != seen+1 {
					t.Fatalf("%s: line %d came after line %d", name, n, seen)
				}
				if full := want[n-1]; text != full && !(len(full) > ReadChars && strings.HasPrefix(full, text[:1000])) {
					t.Fatalf("%s line %d is not the file's own", name, n)
				}
				seen = n
			}
			next := continueWith.FindStringSubmatch(r.Content)
			if next == nil {
				break
			}
			if offset, _ = strconv.Atoi(next[1]); offset != seen+1 {
				t.Fatalf("%s: told to continue at %d after showing line %d", name, offset, seen)
			}
		}
		if seen != len(want) {
			t.Fatalf("%s: saw %d of %d lines", name, seen, len(want))
		}
	}
}

// A file that fits is returned exactly as before: no header, no note.
func TestAShortReadIsUnchanged(t *testing.T) {
	_, tools := setup(t, map[string]string{"a.txt": "one\ntwo\n", "empty.txt": ""})
	if r := call(t, tools["read_file"], tool.Args{"path": "a.txt"}); r.Content != "1\tone\n2\ttwo" || r.Data["truncated"] != false {
		t.Fatalf("%q %v", r.Content, r.Data)
	}
	if r := call(t, tools["read_file"], tool.Args{"path": "empty.txt"}); r.Content != "(empty file)" {
		t.Fatalf("%q", r.Content)
	}
}
