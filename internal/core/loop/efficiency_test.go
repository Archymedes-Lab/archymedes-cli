package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

// A compaction that cannot be made (the small model is down, there is nothing to summarize) is one
// model call over most of the window. It must not be made again before every step.
func TestAFailedCompactionIsNotRetriedOnEveryStep(t *testing.T) {
	model := &scripted{turns: []turn{{calls: []scriptCall{{"read", `{"n":1}`}}}, {calls: []scriptCall{{"read", `{"n":2}`}}}, {text: "done"}}}
	attempts := 0
	compact := func(context.Context, []fantasy.Message) ([]fantasy.Message, error) {
		attempts++
		return nil, errors.New("the small model is unavailable")
	}
	var history []fantasy.Message
	for range 12 {
		history = append(history, fantasy.NewUserMessage(strings.Repeat("x", 1000)))
	}
	res := Run(context.Background(), Request{Model: model, History: history, Prompt: "go", Compact: compact,
		Budgets: Budgets{ContextLimit: 1000, CompactAt: 0.5},
		Tools:   tool.NewCatalog(readTool("read", func(tool.Args) tool.Result { return tool.Text("r") }))})
	if res.Status != Completed {
		t.Fatalf("status %s: %v", res.Status, res.Err)
	}
	if attempts != 1 {
		t.Fatalf("a failed compaction was attempted %d times over 3 steps; once is enough until the conversation has grown", attempts)
	}
}

// It is tried again once the conversation has grown, and a success clears the wait.
func TestCompactionIsTriedAgainAfterTheConversationGrows(t *testing.T) {
	var turns []turn
	for i := range 6 {
		turns = append(turns, turn{calls: []scriptCall{{"read", fmt.Sprintf(`{"n":%d}`, i)}}})
	}
	model := &scripted{turns: append(turns, turn{text: "done"})}
	attempts := 0
	compact := func(context.Context, []fantasy.Message) ([]fantasy.Message, error) {
		attempts++
		return nil, errors.New("unavailable")
	}
	var history []fantasy.Message
	for range 12 {
		history = append(history, fantasy.NewUserMessage(strings.Repeat("x", 1000)))
	}
	Run(context.Background(), Request{Model: model, History: history, Prompt: "go", Compact: compact,
		Budgets: Budgets{ContextLimit: 1000, CompactAt: 0.5},
		Tools:   tool.NewCatalog(readTool("read", func(tool.Args) tool.Result { return tool.Text("r") }))})
	if attempts < 2 || attempts > 3 {
		t.Fatalf("over 7 steps (12 more messages) a failing compaction should be tried 2 or 3 times, not %d", attempts)
	}
}

// pieces streams one reply as given text pieces and one call's arguments as given pieces.
type pieces struct {
	text []string
	args []string
}

func (p *pieces) Model() string { return "pieces" }

func (p *pieces) Stream(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
	return func(yield func(fantasy.StreamPart) bool) {
		for _, piece := range p.text {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: piece}) {
				return
			}
		}
		if len(p.args) > 0 {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputStart, ID: "c1", ToolCallName: "write"}) {
				return
			}
			for _, piece := range p.args {
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, ID: "c1", Delta: piece}) {
					return
				}
			}
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: fantasy.Usage{InputTokens: 1, OutputTokens: 1}})
	}, nil
}

func chop(text string, size int) []string {
	var out []string
	for len(text) > size {
		out, text = append(out, text[:size]), text[size:]
	}
	return append(out, text)
}

// However a reply is cut into pieces, the step's text is their concatenation, and the call being
// written is reported with its subject and its full size: for the subject first, in the middle of
// a long call, and for a call that names none.
func TestStreamedPiecesAssembleWhateverTheirSize(t *testing.T) {
	long := strings.Repeat("line of content\\n", 4000) // about 68,000 characters of arguments
	cases := []struct {
		name, args, subject string
	}{
		{"subject first", `{"path":"src/app.go","content":"` + long + `"}`, "src/app.go"},
		{"subject after a long field", `{"content":"` + long + `","path":"src/app.go","mode":"` + strings.Repeat("m", 2*subjectScanEvery) + `"}`, "src/app.go"},
		{"no subject", `{"content":"` + long + `"}`, ""},
		{"empty", `{}`, ""},
	}
	for _, tc := range cases {
		for _, size := range []int{1, 7, 500} {
			text := strings.Repeat("héllo wörld ", 300)
			rec := &recorder{}
			res := Run(context.Background(), Request{Model: &pieces{text: chop(text, size), args: chop(tc.args, size)}, Prompt: "x", Emit: rec.emit, Tools: tool.NewCatalog()})
			if res.Text != text {
				t.Fatalf("%s, pieces of %d: the text was not assembled whole (%d of %d bytes)", tc.name, size, len(res.Text), len(text))
			}
			composed := rec.of(EventCompose)
			if len(composed) == 0 {
				t.Fatalf("%s, pieces of %d: no compose event", tc.name, size)
			}
			subject, chars := "", 0
			for _, ev := range composed {
				if ev.Subject != "" {
					subject = ev.Subject
				}
				if ev.Chars < chars {
					t.Fatalf("%s, pieces of %d: the reported size went backwards (%d after %d)", tc.name, size, ev.Chars, chars)
				}
				chars = ev.Chars
			}
			if subject != tc.subject {
				t.Fatalf("%s, pieces of %d: subject %q, want %q", tc.name, size, subject, tc.subject)
			}
			if chars > len(tc.args) {
				t.Fatalf("%s, pieces of %d: reported %d characters of a %d character call", tc.name, size, chars, len(tc.args))
			}
		}
	}
}

// The cost of following a call as it is written grows with its size, not with its square: a call
// of 400,000 characters in single-character pieces is searched for a subject a bounded number of
// times per 4,096 characters, so this finishes in well under a second (it took minutes of regex
// work before).
func BenchmarkComposingALongCallWithNoSubject(b *testing.B) {
	args := chop(`{"content":"`+strings.Repeat("x", 400_000)+`"}`, 1)
	for b.Loop() {
		Run(context.Background(), Request{Model: &pieces{args: args}, Prompt: "x", Tools: tool.NewCatalog()})
	}
}
