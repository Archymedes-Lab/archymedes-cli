package commands

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
)

// `friday --estimate "request"` forecasts what a request would cost without calling the model
// (CostLedger.formatPrediction over predictAgentUsage, packages/core/src/cli/cost.ts). The
// forecast starts from the size of the first request — tools, system prompt, the request itself —
// and grows it turn by turn, because every later call resends everything before it.

// EstimateRequest is what the first request of a turn is assembled from.
type EstimateRequest struct {
	Cwd      string
	Mode     string // plan, build, auto or defender
	Provider string
	Model    string
	Prompt   string
}

// prediction is a bounded forecast of one agent exchange.
type prediction struct {
	iterations                         int
	inputLow, inputExpected, inputHigh int
	outputLow, outputExpected          int
	outputHigh                         int
}

var (
	broadWork       = regexp.MustCompile(`\b(migrate|refactor|redesign|audit|all|entire|cross-platform|production|architecture|extensive)\b`)
	narrowWork      = regexp.MustCompile(`\b(explain|find|rename|one line|small|single|typo)\b`)
	constrainedWork = regexp.MustCompile(`\b(reply with exactly|exactly one|one grep|one search|smallest (?:correct )?(?:source )?fix|run only|only (?:read|review|search|grep)|do not (?:edit|change|run))\b`)
)

// jsRound is JavaScript's Math.round for the non-negative numbers used here.
func jsRound(v float64) int { return int(math.Floor(v + 0.5)) }

// predictUsage forecasts tokens from the first request's size. Later calls resend the
// conversation plus tool results, so input grows as a triangle, not a multiple; broad verbs widen
// the range, narrow ones tighten it, and defender is its own, more expensive profile.
func predictUsage(initialInputTokens int, objective, mode string) prediction {
	objective = strings.ToLower(objective)
	base, toolResult, output := 5, 1350, 650
	switch mode {
	case "plan":
		base, toolResult, output = 2, 850, 450
	case "defender":
		base, toolResult, output = 6, 2500, 750
	}
	iterations := base
	if broadWork.MatchString(objective) {
		iterations += 2
	}
	if narrowWork.MatchString(objective) {
		iterations--
	}
	iterations = max(1, min(10, iterations))
	if constrainedWork.MatchString(objective) {
		iterations = 2
	}
	inputExpected := jsRound(float64(iterations*initialInputTokens) + float64(iterations*(iterations-1))/2*float64(toolResult+output))
	outputExpected := iterations * output
	high := 1.65
	if mode == "defender" {
		high = 2
	}
	return prediction{
		iterations:     iterations,
		inputLow:       max(initialInputTokens, jsRound(float64(inputExpected)*0.62)),
		inputExpected:  inputExpected,
		inputHigh:      jsRound(float64(inputExpected) * high),
		outputLow:      jsRound(float64(outputExpected) * 0.55),
		outputExpected: outputExpected,
		outputHigh:     jsRound(float64(outputExpected) * 1.7),
	}
}

// grouped writes a count with thousands separators, as toLocaleString does.
func grouped(n int) string {
	digits := strconv.Itoa(n)
	var b strings.Builder
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// priceTokens is what input and output tokens cost, in micros of the price's currency.
func priceTokens(input, output int, prices llm.Prices) int64 {
	return int64(math.Round(float64(input)*float64(prices.Input)/1_000_000 + float64(output)*float64(prices.Output)/1_000_000))
}

// formatPrediction is the one line `--estimate` prints. priced is false for a model with no known
// rate. display is the currency to show; a cost that cannot be converted to it says so.
func formatPrediction(p prediction, prices llm.Prices, priced bool, display string, rate fxRate, hasRate bool) string {
	tokens := fmt.Sprintf("%s–%s input + %s–%s output tokens", grouped(p.inputLow), grouped(p.inputHigh), grouped(p.outputLow), grouped(p.outputHigh))
	if !priced {
		return "Estimated: " + tokens + " · cost unknown (model is unpriced)"
	}
	low, high := priceTokens(p.inputLow, p.outputLow, prices), priceTokens(p.inputHigh, p.outputHigh, prices)
	cost := "cost unavailable in display currency"
	switch {
	case display == "" || display == prices.Currency:
		cost = llm.FormatMoney(low, prices.Currency) + "–" + llm.FormatMoney(high, prices.Currency)
	case hasRate && rate.from == prices.Currency && rate.to == display:
		cost = llm.FormatMoney(int64(math.Round(float64(low)*rate.rate)), display) + "–" + llm.FormatMoney(int64(math.Round(float64(high)*rate.rate)), display)
	case hasRate && rate.to == prices.Currency && rate.from == display:
		cost = llm.FormatMoney(int64(math.Round(float64(low)/rate.rate)), display) + "–" + llm.FormatMoney(int64(math.Round(float64(high)/rate.rate)), display)
	}
	return fmt.Sprintf("Estimated: %s · %s · about %d model turns", tokens, cost, p.iterations)
}

// The documented sizes of a Go-engine request (docs/engine/SYSTEM_MAP.md, "Tools"), used when the
// caller cannot assemble the real one: a build-mode session sends 19 tools in about 8,700
// characters and plan mode 12 of them; the system prompt without a project's own instructions is
// about 6,000.
const (
	approxBuildToolChars  = 8700
	approxPlanToolChars   = 5500
	approxSystemChars     = 6000
	maxInstructionChars   = 200_000
	approxCharsPerToken   = 4
	approximateSizeNotice = "This size is approximate: the system prompt and tool list are counted at their documented sizes, not assembled."
)

// approximateRequestSize is the first request's size in tokens from the documented sizes, the
// project's instruction file (AGENTS.md, else CLAUDE.md) and the request itself.
func approximateRequestSize(request EstimateRequest) int {
	chars := approxSystemChars + len(request.Prompt)
	if request.Mode == "plan" {
		chars += approxPlanToolChars
	} else {
		chars += approxBuildToolChars
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		if info, err := os.Stat(filepath.Join(request.Cwd, name)); err == nil && !info.IsDir() {
			chars += int(min(info.Size(), maxInstructionChars))
			break
		}
	}
	return max(1, (chars+approxCharsPerToken-1)/approxCharsPerToken)
}

func (c *command) runEstimate(ctx context.Context) int {
	prompt := strings.TrimSpace(strings.Join(c.inv.words, " "))
	if prompt == "" {
		c.errf("--estimate needs the request to estimate, for example friday --estimate \"fix the failing tests\".\n")
		return ExitUsage
	}
	selection, err := llm.Resolve(c.vars, c.inv.provider, c.inv.model)
	if err != nil {
		c.errf("%s %s\n", c.paint(ansiRed, "Friday is not configured."), sentence(err.Error()))
		c.errf("Run %s to save a key without exporting one.\n", c.paint(ansiCyan, "friday settings"))
		return ExitFailed
	}
	prices, source := resolvePrices(selection.Provider, selection.Model, c.vars)
	priced := source != "unknown"
	if c.inv.budget && !priced {
		c.errf("%s This model has no configured price. Configure its rate or omit --budget.\n", c.paint(ansiRed, "Cannot enforce the approved budget."))
		return ExitFailed
	}
	request := EstimateRequest{Cwd: c.env.Cwd, Mode: c.inv.mode, Provider: selection.Provider.ID, Model: selection.Model, Prompt: prompt}
	size, approximate := 0, c.env.RequestSize == nil
	if !approximate {
		if size, err = c.env.RequestSize(ctx, request); err != nil || size < 1 {
			if err == nil {
				err = fmt.Errorf("the request came out empty")
			}
			c.errf("Could not size the request: %v\n", err)
			return ExitFailed
		}
	} else {
		size = approximateRequestSize(request)
	}
	rate, hasRate := readFXRate(c.vars)
	c.outf("%s\n", formatPrediction(predictUsage(size, prompt, c.inv.mode), prices, priced, c.inv.currency, rate, hasRate))
	if approximate {
		c.errf("%s\n", approximateSizeNotice)
	}
	return ExitOK
}

// sentence makes an error read as one: a capital first letter and a full stop.
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return text
	}
	if r := []rune(text); r[0] >= 'a' && r[0] <= 'z' {
		r[0] -= 'a' - 'A'
		text = string(r)
	}
	if !strings.HasSuffix(text, ".") && !strings.HasSuffix(text, ")") {
		text += "."
	}
	return text
}
