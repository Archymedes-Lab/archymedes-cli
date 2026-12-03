package loop

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

// callMeter is spent after a set number of charged calls.
type callMeter struct {
	limit   int
	charged []string
}

func (m *callMeter) Charge(model string, _ Usage) { m.charged = append(m.charged, model) }
func (m *callMeter) Spent() string {
	if len(m.charged) >= m.limit {
		return "Stopped: the money is spent."
	}
	return ""
}

// Invariant: with a spending cap, every model call is charged, and once the cap says spent no
// further call is made: not a step, and not the closing summary a step budget would allow.
func TestNoModelCallIsMadeOnceTheMoneyIsSpent(t *testing.T) {
	for limit := 0; limit <= 4; limit++ {
		var turns []turn
		for i := range 6 {
			turns = append(turns, turn{calls: []scriptCall{{"read", fmt.Sprintf(`{"n":%d}`, i)}}})
		}
		model := &scripted{turns: append(turns, turn{text: "done"})}
		meter := &callMeter{limit: limit}
		var stop Event
		res := Run(context.Background(), Request{Model: model, Prompt: "go", WrapUp: "Summarize what you did.",
			Budgets: Budgets{Meter: meter},
			Emit: func(e Event) {
				if e.Type == EventStop {
					stop = e
				}
			},
			Tools: tool.NewCatalog(readTool("read", func(tool.Args) tool.Result { return tool.Text("r") }))})
		if res.Status != BudgetExhausted {
			t.Fatalf("limit %d: status %s", limit, res.Status)
		}
		if len(meter.charged) != limit || res.Steps != limit {
			t.Fatalf("limit %d: %d calls charged over %d steps", limit, len(meter.charged), res.Steps)
		}
		if !strings.Contains(stop.Summary, "the money is spent") {
			t.Fatalf("limit %d: the stop says %q", limit, stop.Summary)
		}
	}
}

// Without a cap nothing changes: the run ends when the model does.
func TestARunWithoutAMeterIsUnchanged(t *testing.T) {
	model := &scripted{turns: []turn{{calls: []scriptCall{{"read", `{"n":1}`}}}, {text: "done"}}}
	res := Run(context.Background(), Request{Model: model, Prompt: "go",
		Tools: tool.NewCatalog(readTool("read", func(tool.Args) tool.Result { return tool.Text("r") }))})
	if res.Status != Completed || res.Steps != 2 {
		t.Fatalf("status %s after %d steps", res.Status, res.Steps)
	}
}
