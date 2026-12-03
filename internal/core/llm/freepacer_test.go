package llm

import (
	"context"
	"math/rand"
	"testing"
	"time"
)

// fakeClock is a clock a test moves by hand; sleeping on it moves it.
type fakeClock struct {
	at    time.Time
	slept []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{at: time.UnixMilli(1_000_000)} }

func (c *fakeClock) now() time.Time { return c.at }

func (c *fakeClock) sleep(_ context.Context, d time.Duration) error {
	c.slept = append(c.slept, d)
	c.at = c.at.Add(d)
	return nil
}

func (c *fakeClock) pacer(windowCap int) *pacer {
	return newPacer(pacerOptions{windowCap: windowCap, now: c.now, sleep: c.sleep})
}

// What a test reads of a pacer.

// pace is the minimum gap between request starts now.
func (p *pacer) pace() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gap
}

// budget is the per-window request budget in force, configured or learned; 0 when none is known.
func (p *pacer) budget() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cap
}

// inWindow is how many requests started inside the current window.
func (p *pacer) inWindow() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune(p.now())
	return len(p.starts)
}

func TestPacerCostsNothingUntilTheFirst429(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(0)
	for range 5 {
		if err := p.wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(clock.slept) != 0 || p.pace() != 0 {
		t.Fatalf("slept %v, pace %v", clock.slept, p.pace())
	}
}

func TestPacerDoublesTheGapOnEvery429AndRelaxesOnSuccess(t *testing.T) {
	p := newFakeClock().pacer(0)
	p.reportRateLimited(0)
	p.reportRateLimited(0)
	p.reportRateLimited(0)
	if p.pace() != 8*time.Second {
		t.Fatalf("after three 429s the pace is %v", p.pace())
	}
	p.reportSuccess()
	if p.pace() != 7500*time.Millisecond {
		t.Fatalf("one success forgave %v", 8*time.Second-p.pace())
	}
	for range 40 {
		p.reportSuccess()
	}
	if p.pace() != 0 {
		t.Fatalf("the pace never returned to full speed: %v", p.pace())
	}
}

func TestPacerAdoptsALongerRetryAfterCappedAtTheCeiling(t *testing.T) {
	p := newFakeClock().pacer(0)
	p.reportRateLimited(30 * time.Second)
	if p.pace() != 30*time.Second {
		t.Fatalf("pace %v", p.pace())
	}
	p.reportRateLimited(time.Hour)
	if p.pace() != 2*time.Minute {
		t.Fatalf("a retry-after past the ceiling gave %v", p.pace())
	}
}

func TestPacerSpacesStartsByTheLearnedGap(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(0)
	_ = p.wait(context.Background())
	p.reportRateLimited(0)
	clock.at = clock.at.Add(500 * time.Millisecond)
	_ = p.wait(context.Background())
	if len(clock.slept) != 1 || clock.slept[0] != 1500*time.Millisecond {
		t.Fatalf("slept %v, want the rest of the 2s gap", clock.slept)
	}
}

func TestPacerWaitEndsWhenTheCallIsCancelled(t *testing.T) {
	p := newPacer(pacerOptions{})
	_ = p.wait(context.Background())
	p.reportRateLimited(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.wait(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled wait returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait outlived its cancellation")
	}
}

func TestPacerRefusesAnAlreadyCancelledCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := newPacer(pacerOptions{}).wait(ctx); err == nil {
		t.Fatal("want the context's error")
	}
}

func TestPacerNeverWaitsUnderTheWindowCap(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(20)
	for range 20 {
		_ = p.wait(context.Background())
		clock.at = clock.at.Add(time.Second)
	}
	if len(clock.slept) != 0 {
		t.Fatalf("slept %v under the cap", clock.slept)
	}
}

func TestPacerWaitsOnlyUntilTheOldestStartLeavesTheWindow(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(3)
	for range 3 {
		_ = p.wait(context.Background())
		clock.at = clock.at.Add(10 * time.Second)
	}
	_ = p.wait(context.Background())
	// 30s into the window: the oldest start leaves after 30s more, plus the 25ms past the boundary.
	if len(clock.slept) != 1 || clock.slept[0] != 30*time.Second+25*time.Millisecond {
		t.Fatalf("slept %v", clock.slept)
	}
}

func TestPacerLearnsTheCapFromA429AfterManyRequests(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(0)
	for range 12 {
		_ = p.wait(context.Background())
		clock.at = clock.at.Add(time.Second)
	}
	p.reportRateLimited(0)
	if p.budget() != 11 {
		t.Fatalf("learned %d, want the 11 the provider let through", p.budget())
	}
}

func TestPacerDoesNotLearnACapFromAnEarly429(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(20)
	for range 3 {
		_ = p.wait(context.Background())
	}
	p.reportRateLimited(0)
	if p.budget() != 20 {
		t.Fatalf("one busy upstream model lowered the cap to %d", p.budget())
	}
}

func TestPacerForgetsALearnedCapAfterQuietWindows(t *testing.T) {
	clock := newFakeClock()
	p := clock.pacer(20)
	for range 12 {
		_ = p.wait(context.Background())
	}
	p.reportRateLimited(0)
	if p.budget() != 11 {
		t.Fatalf("learned %d", p.budget())
	}
	clock.at = clock.at.Add(6 * time.Minute)
	_ = p.wait(context.Background())
	if p.budget() != 20 {
		t.Fatalf("after six quiet minutes the cap is still %d", p.budget())
	}
}

// Whatever mix of requests, refusals and successes arrives, the window never holds more starts
// than the budget in force, and the gap stays within its bounds.
func TestPacerInvariantWindowNeverExceedsItsBudget(t *testing.T) {
	for seed := range int64(50) {
		rng := rand.New(rand.NewSource(seed))
		clock := newFakeClock()
		p := clock.pacer(1 + rng.Intn(20))
		for range 400 {
			switch rng.Intn(6) {
			case 0:
				p.reportRateLimited(time.Duration(rng.Intn(200)) * time.Second)
			case 1:
				p.reportSuccess()
			case 2:
				clock.at = clock.at.Add(time.Duration(rng.Intn(90_000)) * time.Millisecond)
			default:
				if err := p.wait(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got, cap := p.inWindow(), p.budget(); got > cap {
					t.Fatalf("seed %d: %d starts in a window of %d", seed, got, cap)
				}
			}
			if p.pace() < 0 || p.pace() > 2*time.Minute {
				t.Fatalf("seed %d: pace %v out of bounds", seed, p.pace())
			}
		}
	}
}
