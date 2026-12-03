package tools

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Invariants of the output limiter, over outputs shorter than, equal to and far over the limit,
// written in pieces of every awkward size, in ASCII and in multi-byte text: what is kept never
// exceeds the limit (plus the note), is valid UTF-8, starts as the output started and ends as it
// ended; short output is kept byte for byte.
func TestLimitedKeepsTheBeginningAndTheEnd(t *testing.T) {
	const max = 1000
	for _, unit := range []string{"a", "é", "日本", "line of output\n"} {
		for _, size := range []int{0, 1, max - 1, max, max + 1, 3 * max, 50 * max} {
			full := strings.Repeat(unit, size/len(unit)+1)[:size/len(unit)*len(unit)]
			for _, piece := range []int{1, 7, 333, max, 4 * max} {
				l := &limited{max: max}
				for rest := full; len(rest) > 0; {
					n := min(piece, len(rest))
					if w, _ := l.Write([]byte(rest[:n])); w != n {
						t.Fatalf("Write must accept everything: %d of %d", w, n)
					}
					rest = rest[n:]
				}
				got := l.String()
				if !utf8.ValidString(got) {
					t.Fatalf("unit %q size %d piece %d: invalid UTF-8", unit, size, piece)
				}
				if len(full) <= max {
					if got != full {
						t.Fatalf("unit %q size %d piece %d: output within the limit must be kept whole", unit, size, piece)
					}
					continue
				}
				if len(got) > max+100 {
					t.Fatalf("unit %q size %d piece %d: kept %d bytes of a %d limit", unit, size, piece, len(got), max)
				}
				if !strings.Contains(got, "left out here") {
					t.Fatalf("unit %q size %d piece %d: nothing says output is missing", unit, size, piece)
				}
				if !strings.HasPrefix(full, got[:100]) || !strings.HasSuffix(full, got[len(got)-600:]) {
					t.Fatalf("unit %q size %d piece %d: the beginning and the end must be the output's own", unit, size, piece)
				}
			}
		}
	}
}

// The last line of a long log is where a failing build says why.
func TestALongLogKeepsItsLastLine(t *testing.T) {
	l := &limited{max: outputMax}
	for range 20_000 {
		l.Write([]byte("compiling package after package after package\n"))
	}
	l.Write([]byte("FAIL: TestThing expected 3 got 4\n"))
	if got := l.String(); !strings.HasSuffix(got, "FAIL: TestThing expected 3 got 4\n") || !strings.HasPrefix(got, "compiling") {
		t.Fatalf("the end of the log was lost: …%q", got[len(got)-80:])
	}
}
