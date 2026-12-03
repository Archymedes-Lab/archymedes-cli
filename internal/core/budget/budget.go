// Package budget is a run's spending cap: `--budget` (or `--max-rwf`) names an amount in the
// display currency, every model call is priced as its usage arrives, and once the cap is spent no
// further call is made. It is a promise about money, so it fails closed: a session whose model has
// no known price, or whose cap cannot be converted to the currency the provider bills in, does not
// start (ported from the TypeScript agent's approved budget: friday.ts, turn-preflight.ts, money.ts).
package budget

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
	"github.com/chrisnkuno/friday-cli/internal/core/loop"
)

// Rate is how many units of To one unit of From buys.
type Rate struct {
	From, To string
	Rate     float64
}

// ReadRates is the exchange rate the person configured (ARCHYMEDES_FX_FROM, ARCHYMEDES_FX_TO,
// ARCHYMEDES_FX_RATE), or none. This engine never looks a rate up on the network for a cap.
func ReadRates(get func(string) string) []Rate {
	rate, err := strconv.ParseFloat(strings.TrimSpace(get("ARCHYMEDES_FX_RATE")), 64)
	from := strings.ToUpper(strings.TrimSpace(get("ARCHYMEDES_FX_FROM")))
	to := strings.ToUpper(strings.TrimSpace(get("ARCHYMEDES_FX_TO")))
	if err != nil || !(rate > 0) || math.IsInf(rate, 0) || !isCurrency(from) || !isCurrency(to) || from == to {
		return nil
	}
	return []Rate{{From: from, To: to, Rate: rate}}
}

func isCurrency(code string) bool {
	if len(code) != 3 {
		return false
	}
	for _, c := range code {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

// Convert is micros of from in to; ok is false when no rate says how. A rate works both ways: its
// inverse is the same fact stated the other way round.
func Convert(micros int64, from, to string, rates []Rate) (int64, bool) {
	if from == to {
		return micros, true
	}
	for _, r := range rates {
		if r.From == from && r.To == to {
			return int64(math.Round(float64(micros) * r.Rate)), true
		}
		if r.From == to && r.To == from {
			return int64(math.Round(float64(micros) / r.Rate)), true
		}
	}
	return 0, false
}

// Cost is what one call's usage costs at prices, in micros of the price currency. Cached tokens
// are part of the input tokens, never added to them; without a published cached rate they are
// charged as input, so a cap is never under-counted.
func Cost(u loop.Usage, p llm.Prices) int64 {
	input, cached := max(u.InputTokens, 0), max(u.CachedInputTokens, 0)
	cached = min(cached, input)
	cachedRate := p.Cached
	if cachedRate < 0 {
		cachedRate = p.Input
	}
	total := float64(input-cached)*float64(p.Input) + float64(cached)*float64(cachedRate) + float64(max(u.OutputTokens, 0))*float64(p.Output)
	return int64(math.Ceil(total / 1_000_000))
}

// Pricer is what a model costs; ok is false when no price is known.
type Pricer func(model string) (llm.Prices, bool)

// PricesFor is the pricer of a session: the person's own rate for the model they named it for
// (MODEL_INPUT_PER_MILLION and its companions; MODEL_PRICE_MODEL, else the session's first model),
// then the dated catalog of the provider the session is on at that moment (a session may change
// provider, so it is asked each time).
func PricesFor(provider func() string, firstModel string, get func(string) string) Pricer {
	input, errIn := strconv.ParseFloat(strings.TrimSpace(get("MODEL_INPUT_PER_MILLION")), 64)
	output, errOut := strconv.ParseFloat(strings.TrimSpace(get("MODEL_OUTPUT_PER_MILLION")), 64)
	override := errIn == nil && errOut == nil && input > 0 && output > 0
	named := strings.TrimSpace(get("MODEL_PRICE_MODEL"))
	if named == "" {
		named = firstModel
	}
	currency := strings.ToUpper(strings.TrimSpace(get("MODEL_PRICE_CURRENCY")))
	if !isCurrency(currency) {
		currency = "USD"
	}
	return func(model string) (llm.Prices, bool) {
		id := provider()
		if override && id != "free" && slices.Contains(llm.PriceAliases(model), named) {
			p := llm.Prices{Currency: currency, Input: toMicros(input), Output: toMicros(output), Cached: -1}
			if cached, err := strconv.ParseFloat(strings.TrimSpace(get("MODEL_CACHED_INPUT_PER_MILLION")), 64); err == nil && cached >= 0 {
				p.Cached = toMicros(cached)
			}
			return p, true
		}
		return llm.CatalogPrices(id, model, llm.Today())
	}
}

func toMicros(units float64) int64 { return int64(math.Round(units * 1_000_000)) }

// Cap is one invocation's spending cap, shared by every session and sub-agent it opens. It is
// safe to charge from several runs at once.
type Cap struct {
	// Limit is the cap in micros of Currency, the currency the person stated it in.
	Limit    int64
	Currency string

	rates []Rate

	mu sync.Mutex
	// spent is micros of Currency charged so far.
	spent int64
	// unpriced is the first model that was charged with no price or no conversion: from then on
	// the cap cannot say what is left, so it counts as spent.
	unpriced string
}

// New is a cap of units of currency. currency may be empty: the cap is then in the currency the
// first session's model is billed in. It is an error when the amount is not a positive number or
// the currency is not a currency code.
func New(units float64, currency string, rates []Rate) (*Cap, error) {
	if !(units > 0) || math.IsInf(units, 0) || math.IsNaN(units) {
		return nil, fmt.Errorf("a budget must be a positive amount")
	}
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if currency != "" && !isCurrency(currency) {
		return nil, fmt.Errorf("%q is not a currency code", currency)
	}
	return &Cap{Limit: toMicros(units), Currency: currency, rates: rates}, nil
}

// Meter is the cap as one session counts against it, pricing its calls with price. It is an error
// when model (the session's first) has no known price, or the cap's currency cannot be converted
// to the one the model is billed in: a cap that cannot be kept is not accepted.
func (c *Cap) Meter(model string, price Pricer) (loop.Meter, error) {
	p, ok := price(model)
	if !ok {
		return nil, fmt.Errorf("a budget needs a price for %s and none is known. Set MODEL_INPUT_PER_MILLION and MODEL_OUTPUT_PER_MILLION (with MODEL_PRICE_MODEL=%s), or run without --budget", model, model)
	}
	c.mu.Lock()
	if c.Currency == "" {
		c.Currency = p.Currency
	}
	currency := c.Currency
	c.mu.Unlock()
	if _, ok := Convert(1_000_000, p.Currency, currency, c.rates); !ok {
		return nil, fmt.Errorf("the budget is in %s and %s is billed in %s, with no exchange rate between them. Set ARCHYMEDES_FX_FROM=%s ARCHYMEDES_FX_TO=%s ARCHYMEDES_FX_RATE=<rate>, or state the budget with --currency %s", currency, model, p.Currency, p.Currency, currency, p.Currency)
	}
	return meter{c, price}, nil
}

type meter struct {
	cap   *Cap
	price Pricer
}

func (m meter) Spent() string { return m.cap.Spent() }

// Charge counts one model call against the cap.
func (m meter) Charge(model string, u loop.Usage) {
	c := m.cap
	p, ok := m.price(model)
	var cost int64
	if ok {
		cost, ok = Convert(Cost(u, p), p.Currency, c.Currency, c.rates)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !ok {
		if c.unpriced == "" {
			c.unpriced = model
		}
		return
	}
	c.spent += cost
}

// Spent is why no further model call may be made, or "" while money remains.
func (c *Cap) Spent() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unpriced != "" {
		return fmt.Sprintf("Stopped: the session has a budget of %s and %s has no known price in %s, so what is left cannot be counted.", llm.FormatMoney(c.Limit, c.Currency), c.unpriced, c.Currency)
	}
	if c.spent >= c.Limit {
		return fmt.Sprintf("Stopped: the session's budget of %s is spent (%s used). Start again with a larger --budget to continue.", llm.FormatMoney(c.Limit, c.Currency), llm.FormatMoney(c.spent, c.Currency))
	}
	return ""
}

// Used is what has been charged, in micros of Currency.
func (c *Cap) Used() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spent
}

// Describe is the cap as the person stated it: "RWF 5,000".
func (c *Cap) Describe() string { return llm.FormatMoney(c.Limit, c.Currency) }
