package commands

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
)

// `friday --providers` is the setup view: which providers can run, on which model and at what
// price, and for the rest the exact setting that is missing (cli/providers.ts: renderProviders).

// priceHint names the settings that price a model this build has no published rate for.
const priceHint = "MODEL_INPUT_PER_MILLION, MODEL_OUTPUT_PER_MILLION (and optionally MODEL_CACHED_INPUT_PER_MILLION, MODEL_PRICE_CURRENCY, MODEL_PRICE_MODEL)"

func positive(text string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, false
	}
	return v, true
}

func toMicros(units float64) int64 { return int64(math.Round(units * 1_000_000)) }

// resolvePrices is what a model's tokens cost: the person's own rate first, when it is written
// for this model, then the dated catalog (resolvePrices in providers/agent-matrix.ts). source is
// "configured", "catalog" or "unknown". Free mode is never repriced.
func resolvePrices(p llm.Provider, model string, env llm.Env) (prices llm.Prices, source string) {
	if p.ID != "free" {
		input, okIn := positive(env.Get("MODEL_INPUT_PER_MILLION"))
		output, okOut := positive(env.Get("MODEL_OUTPUT_PER_MILLION"))
		if okIn && okOut && overrideApplies(p, model, env) {
			currency := strings.ToUpper(env.Get("MODEL_PRICE_CURRENCY"))
			if currency == "" {
				currency = "USD"
			}
			prices = llm.Prices{Currency: currency, Input: toMicros(input), Output: toMicros(output), Cached: -1}
			if cached, err := strconv.ParseFloat(env.Get("MODEL_CACHED_INPUT_PER_MILLION"), 64); err == nil && cached >= 0 && !math.IsInf(cached, 0) {
				prices.Cached = toMicros(cached)
			}
			return prices, "configured"
		}
	}
	if prices, ok := llm.CatalogPrices(p.ID, model, llm.Today()); ok {
		return prices, "catalog"
	}
	return llm.Prices{}, "unknown"
}

// overrideApplies is whether the person's rate is meant for this model: the one they named in
// MODEL_PRICE_MODEL, or else the provider's selected model. Dated snapshots of a model match it.
func overrideApplies(p llm.Provider, model string, env llm.Env) bool {
	aliases := llm.PriceAliases(model)
	if named := env.Get("MODEL_PRICE_MODEL"); named != "" {
		return slices.Contains(aliases, named)
	}
	selected := env.Get(p.Prefix() + "_MODEL")
	if selected == "" {
		selected = p.DefaultModel
	}
	return slices.Contains(aliases, selected)
}

// fxRate is one configured exchange rate (ARCHYMEDES_FX_FROM / _TO / _RATE), for pricing offline.
type fxRate struct {
	from, to string
	rate     float64
}

func readFXRate(env llm.Env) (fxRate, bool) {
	rate, ok := positive(env.Get("ARCHYMEDES_FX_RATE"))
	from, to := strings.ToUpper(env.Get("ARCHYMEDES_FX_FROM")), strings.ToUpper(env.Get("ARCHYMEDES_FX_TO"))
	if !ok || len(from) != 3 || len(to) != 3 || from == to {
		return fxRate{}, false
	}
	return fxRate{from: from, to: to, rate: rate}, true
}

type providerRow struct {
	mark, label, detail string
	configured          bool
}

func (c *command) runProviders() int {
	c.outf("%s\n", c.renderProviders())
	return ExitOK
}

func (c *command) renderProviders() string {
	env := c.vars
	var rows []providerRow
	var unpriced []string
	row := func(configured bool, label, ready, missing string) {
		r := providerRow{label: label, configured: configured}
		if configured {
			r.mark, r.detail = c.paint(ansiGreen, c.glyph.check), c.paint(ansiDim, ready)
		} else {
			r.mark, r.detail = c.paint(ansiDim, c.glyph.empty), c.paint(ansiYellow, missing)
		}
		rows = append(rows, r)
	}
	for _, p := range llm.Providers {
		missing := llm.Requirements(p, env)
		model := env.Get(p.Prefix() + "_MODEL")
		if model == "" {
			model = p.DefaultModel
		}
		prices, source := resolvePrices(p, model, env)
		pricing := source
		if source != "unknown" {
			pricing += " (" + llm.DescribePrice(prices, true) + ")"
		}
		ready := model + " " + c.glyph.middot + " pricing: " + pricing
		if p.Kind == llm.KindUnsupported {
			ready += " " + c.glyph.middot + " TypeScript engine only"
		}
		if len(missing) == 0 && source == "unknown" {
			unpriced = append(unpriced, model)
		}
		// `friday settings` leads: it keeps the key for next time, where an exported variable
		// lasts as long as the shell. The variable is still named, for CI and containers.
		row(len(missing) == 0, p.Label, ready, "friday settings, or set "+strings.Join(missing, " and "))
	}
	for _, outside := range []struct {
		provider llm.Provider
		program  string
	}{{llm.ClaudeCode, "claude"}, {llm.Codex, "codex"}} {
		_, err := c.env.LookPath(outside.program)
		model := env.Get(outside.provider.Prefix() + "_MODEL")
		if model == "" {
			model = outside.provider.DefaultModel
		}
		row(err == nil, outside.provider.Label, model+" "+c.glyph.middot+" pricing: your plan, no key",
			"install the `"+outside.program+"` program and sign in to it")
	}
	row(env.Get("EXA_API_KEY") != "", "Exa search", "web_search enabled", "friday settings, or set EXA_API_KEY")

	width := len("provider")
	for _, r := range rows {
		width = max(width, len([]rune(r.label)))
	}
	lines := []string{c.paint(ansiBold, "  "+padRight("provider", width)+"  status")}
	for _, r := range rows {
		lines = append(lines, r.mark+" "+padRight(r.label, width)+"  "+r.detail)
	}
	lines = append(lines,
		"  --free uses your OPENROUTER_API_KEY directly, otherwise a free gateway set in ARCHYMEDES_FREE_GATEWAY_URL. Free capacity is rate limited; other services may charge.",
		"  --provider openrouter uses the same OPENROUTER_API_KEY directly, for any model (paid or :free) with no zero-price cap.",
	)
	if len(unpriced) > 0 {
		lines = append(lines, "",
			c.paint(ansiDim, "  No published price for "+strings.Join(unpriced, ", ")+" — costs show as unknown."),
			c.paint(ansiDim, "  Set "+priceHint+" to price it."))
	}
	if _, ok := readFXRate(env); !ok {
		lines = append(lines, c.paint(ansiDim, "  Set ARCHYMEDES_FX_FROM / ARCHYMEDES_FX_TO / ARCHYMEDES_FX_RATE to price models in another currency offline."))
	}
	return strings.Join(lines, "\n")
}
