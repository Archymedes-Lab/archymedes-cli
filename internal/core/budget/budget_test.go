package budget

import (
	"math"
	"math/rand"
	"strings"
	"sync"
	"testing"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
	"github.com/chrisnkuno/friday-cli/internal/core/loop"
)

func env(pairs ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	return func(k string) string { return m[k] }
}

func on(provider string) func() string { return func() string { return provider } }

func flat(input, output, cached float64) Pricer {
	return func(model string) (llm.Prices, bool) {
		if model == "unknown" {
			return llm.Prices{}, false
		}
		p := llm.Prices{Currency: "USD", Input: toMicros(input), Output: toMicros(output), Cached: -1}
		if cached >= 0 {
			p.Cached = toMicros(cached)
		}
		return p, true
	}
}

func TestCostCountsCachedTokensOnceAtTheirOwnRate(t *testing.T) {
	p := llm.Prices{Currency: "USD", Input: 3_000_000, Output: 15_000_000, Cached: 300_000}
	// 1M input of which 400K cached, 100K output: 0.6*3 + 0.4*0.3 + 0.1*15 = 3.42
	if got := Cost(loop.Usage{InputTokens: 1_000_000, CachedInputTokens: 400_000, OutputTokens: 100_000}, p); got != 3_420_000 {
		t.Errorf("cost = %d micros, want 3420000", got)
	}
	// No published cached rate: cached tokens cost what input costs, never nothing.
	p.Cached = -1
	if got := Cost(loop.Usage{InputTokens: 1_000_000, CachedInputTokens: 400_000}, p); got != 3_000_000 {
		t.Errorf("cost without a cached rate = %d, want 3000000", got)
	}
	// A provider that reports more cached than input does not make the call cost less than nothing.
	if got := Cost(loop.Usage{InputTokens: 10, CachedInputTokens: 50}, p); got < 0 {
		t.Errorf("cost went negative: %d", got)
	}
}

// Invariant: a cost is never negative, never less than the same call with fewer tokens, and a
// call that used any priced token costs at least one micro (it is rounded up, not away).
func TestCostIsMonotoneAndNeverRoundsToFree(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	p := llm.Prices{Currency: "USD", Input: 250_000, Output: 1_250_000, Cached: 25_000}
	for i := 0; i < 2000; i++ {
		u := loop.Usage{InputTokens: rng.Intn(200_000), OutputTokens: rng.Intn(20_000)}
		u.CachedInputTokens = rng.Intn(u.InputTokens + 1)
		more := u
		more.InputTokens += rng.Intn(1000)
		more.OutputTokens += rng.Intn(1000)
		a, b := Cost(u, p), Cost(more, p)
		if a < 0 || b < a {
			t.Fatalf("cost(%+v)=%d, cost(%+v)=%d", u, a, more, b)
		}
		if u.InputTokens+u.OutputTokens > 0 && a == 0 {
			t.Fatalf("cost(%+v) rounded to nothing", u)
		}
	}
}

func TestConvertUsesARateBothWays(t *testing.T) {
	rates := []Rate{{From: "USD", To: "RWF", Rate: 1400}}
	if got, ok := Convert(2_000_000, "USD", "RWF", rates); !ok || got != 2_800_000_000 {
		t.Errorf("USD to RWF = %d, %v", got, ok)
	}
	if got, ok := Convert(2_800_000_000, "RWF", "USD", rates); !ok || got != 2_000_000 {
		t.Errorf("RWF to USD = %d, %v", got, ok)
	}
	if got, ok := Convert(5, "USD", "USD", nil); !ok || got != 5 {
		t.Errorf("same currency = %d, %v", got, ok)
	}
	if _, ok := Convert(5, "USD", "EUR", rates); ok {
		t.Error("converted with no rate")
	}
}

func TestReadRates(t *testing.T) {
	if got := ReadRates(env("ARCHYMEDES_FX_FROM", "usd", "ARCHYMEDES_FX_TO", " rwf ", "ARCHYMEDES_FX_RATE", "1400")); len(got) != 1 || got[0] != (Rate{"USD", "RWF", 1400}) {
		t.Errorf("rates = %+v", got)
	}
	for _, bad := range [][]string{
		{"ARCHYMEDES_FX_FROM", "USD", "ARCHYMEDES_FX_TO", "RWF", "ARCHYMEDES_FX_RATE", "0"},
		{"ARCHYMEDES_FX_FROM", "USD", "ARCHYMEDES_FX_TO", "RWF", "ARCHYMEDES_FX_RATE", "-3"},
		{"ARCHYMEDES_FX_FROM", "USD", "ARCHYMEDES_FX_TO", "RWF", "ARCHYMEDES_FX_RATE", "Inf"},
		{"ARCHYMEDES_FX_FROM", "USD", "ARCHYMEDES_FX_TO", "USD", "ARCHYMEDES_FX_RATE", "1"},
		{"ARCHYMEDES_FX_FROM", "dollars", "ARCHYMEDES_FX_TO", "RWF", "ARCHYMEDES_FX_RATE", "1"},
		{"ARCHYMEDES_FX_RATE", "1400"},
	} {
		if got := ReadRates(env(bad...)); got != nil {
			t.Errorf("%v gave rates %+v", bad, got)
		}
	}
}

// Invariant: a cap that cannot be kept is refused, not accepted and ignored.
func TestACapThatCannotBeKeptIsRefused(t *testing.T) {
	price := flat(3, 15, 0.3)
	for _, bad := range []float64{0, -1, math.Inf(1), math.NaN()} {
		if c, err := New(bad, "USD", nil); err == nil || c != nil {
			t.Errorf("a budget of %v was accepted", bad)
		}
	}
	if c, err := New(5, "money", nil); err == nil || c != nil {
		t.Error("a budget in no currency was accepted")
	}
	c, _ := New(5, "USD", nil)
	if m, err := c.Meter("unknown", price); err == nil || m != nil {
		t.Error("a session on an unpriced model got a meter")
	}
	c, _ = New(5000, "RWF", nil)
	if m, err := c.Meter("m", price); err == nil || m != nil || !strings.Contains(err.Error(), "ARCHYMEDES_FX_RATE") {
		t.Errorf("a cap with no exchange rate got a meter: %v", err)
	}
	c, err := New(5000, "rwf", []Rate{{"USD", "RWF", 1400}})
	if err != nil || c.Currency != "RWF" || c.Limit != 5_000_000_000 || c.Describe() != "RWF 5,000" {
		t.Errorf("cap = %+v, %v", c, err)
	}
	if _, err := c.Meter("m", price); err != nil {
		t.Errorf("a convertible cap was refused: %v", err)
	}
	// With no currency named, the cap is in the currency the first model is billed in.
	c, _ = New(2, "", nil)
	if _, err := c.Meter("m", price); err != nil || c.Currency != "USD" {
		t.Errorf("default currency: %+v, %v", c, err)
	}
}

// Invariant: what a cap has counted is exactly the sum of what was charged, whatever the order
// and however many sessions charge at once; and once spent it stays spent, for all of them.
func TestACapCountsEveryChargeAndStaysSpent(t *testing.T) {
	c, _ := New(1, "USD", nil)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		m, err := c.Meter("m", flat(1, 1, -1))
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				m.Charge("m", loop.Usage{InputTokens: 100, OutputTokens: 60})
			}
		}()
	}
	wg.Wait()
	if c.Used() != 50*100*160 {
		t.Fatalf("used %d micros, want %d", c.Used(), 50*100*160)
	}
	if c.Spent() != "" {
		t.Fatalf("spent at %d of %d: %s", c.Used(), c.Limit, c.Spent())
	}
	one, _ := c.Meter("m", flat(1, 1, -1))
	other, _ := c.Meter("m", flat(1, 1, -1))
	one.Charge("m", loop.Usage{InputTokens: 200_000})
	why := other.Spent()
	if !strings.Contains(why, "$1.00") || !strings.Contains(why, "is spent") {
		t.Errorf("another session of a spent cap says: %q", why)
	}
	one.Charge("m", loop.Usage{})
	if one.Spent() == "" {
		t.Error("a spent cap had money again")
	}
}

func TestACapInAnotherCurrencyIsCountedInIt(t *testing.T) {
	c, _ := New(1400, "RWF", []Rate{{"USD", "RWF", 1400}})
	m, err := c.Meter("m", flat(1, 1, -1))
	if err != nil {
		t.Fatal(err)
	}
	m.Charge("m", loop.Usage{InputTokens: 500_000}) // $0.50 = RWF 700
	if c.Used() != 700_000_000 || m.Spent() != "" {
		t.Errorf("used %d, spent %q", c.Used(), m.Spent())
	}
	m.Charge("m", loop.Usage{OutputTokens: 500_000})
	if m.Spent() == "" {
		t.Error("RWF 1,400 of RWF 1,400 used and not spent")
	}
}

// Invariant: a model with no price, used mid-session, ends the spending rather than running free.
func TestAnUnpricedModelMidSessionCountsAsSpent(t *testing.T) {
	c, _ := New(10, "USD", nil)
	m, err := c.Meter("m", flat(1, 1, -1))
	if err != nil {
		t.Fatal(err)
	}
	m.Charge("unknown", loop.Usage{InputTokens: 1})
	if why := m.Spent(); !strings.Contains(why, "unknown") || !strings.Contains(why, "no known price") {
		t.Errorf("spent = %q", why)
	}
}

func TestPricesForPrefersThePersonsRateForTheModelItNames(t *testing.T) {
	get := env("MODEL_INPUT_PER_MILLION", "2", "MODEL_OUTPUT_PER_MILLION", "8", "MODEL_CACHED_INPUT_PER_MILLION", "0.5", "MODEL_PRICE_CURRENCY", "eur", "MODEL_PRICE_MODEL", "house-model")
	price := PricesFor(on("openrouter"), "first-model", get)
	p, ok := price("house-model")
	if !ok || p != (llm.Prices{Currency: "EUR", Input: 2_000_000, Output: 8_000_000, Cached: 500_000}) {
		t.Errorf("override = %+v, %v", p, ok)
	}
	// The rate was written down for one model: another does not inherit it.
	if _, ok := price("first-model"); ok {
		t.Error("an override leaked onto a model it does not name")
	}
	// Without a name, it is a rate for the model the session started on.
	price = PricesFor(on("openrouter"), "first-model", env("MODEL_INPUT_PER_MILLION", "2", "MODEL_OUTPUT_PER_MILLION", "8"))
	if p, ok := price("first-model"); !ok || p.Currency != "USD" || p.Cached != -1 {
		t.Errorf("unnamed override = %+v, %v", p, ok)
	}
	if _, ok := price("other"); ok {
		t.Error("an unnamed override applied to a model the session did not start on")
	}
	// The catalog still answers where there is no override.
	if _, ok := PricesFor(on("anthropic"), "claude-sonnet-4-6", env())("claude-sonnet-4-6"); !ok {
		t.Error("the catalog price was lost")
	}
}
