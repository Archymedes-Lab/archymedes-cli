package llm

import (
	"context"
	"sync"
	"time"
)

// Client-side pacing for a rate-limited provider (request-pacer.ts).
//
// Retrying after a 429 is damage control; not sending the request that triggers it is the fix. A
// pacer spaces request starts so the burst that trips a per-key limit never forms: every 429
// doubles the minimum gap between starts (floored by the provider's Retry-After), every success
// relaxes it a step, and a window budget holds the (N+1)th request of a minute only until the
// oldest one leaves the window. N is configured where the provider is known and learned from a 429
// otherwise; a 429 after only a few requests is one busy upstream model, not the limit, and a
// learned cap is forgotten after a few quiet windows.

const (
	pacerBaseGap = 2 * time.Second
	pacerMaxGap  = 2 * time.Minute
	pacerRelease = 500 * time.Millisecond
	pacerWindow  = time.Minute
	// pacerBoundary is how far past the oldest start's expiry a wait ends, so a clock a touch
	// behind the server's does not land on the boundary and be refused anyway.
	pacerBoundary = 25 * time.Millisecond
	// minLearnableCap: a 429 with fewer requests than this in the window is not a per-minute limit.
	minLearnableCap = 8
	// learnedCapWindows is how many windows without a new 429 a learned cap lasts.
	learnedCapWindows = 5
	pacerKeptStarts   = 512
)

type pacerOptions struct {
	// windowCap is the requests the provider allows per window; 0 until learned from a 429.
	windowCap int
	now       func() time.Time
	sleep     func(ctx context.Context, d time.Duration) error
}

type pacer struct {
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error

	mu            sync.Mutex
	gap           time.Duration
	lastStart     time.Time
	cap           int
	configuredCap int
	// learnedAt is when a 429 last lowered the cap; zero while it is the configured one.
	learnedAt time.Time
	// starts are the request starts inside the window, oldest first.
	starts []time.Time
}

func newPacer(o pacerOptions) *pacer {
	if o.now == nil {
		o.now = time.Now
	}
	if o.sleep == nil {
		o.sleep = sleepContext
	}
	return &pacer{now: o.now, sleep: o.sleep, cap: max(o.windowCap, 0), configuredCap: max(o.windowCap, 0)}
}

// sleepContext waits d, or returns the context's error when it ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *pacer) prune(now time.Time) {
	drop := 0
	for drop < len(p.starts) && now.Sub(p.starts[drop]) >= pacerWindow {
		drop++
	}
	p.starts = p.starts[drop:]
}

// wait returns when a request may start. A pacer that has never seen a 429 and is under its
// window budget returns at once.
func (p *pacer) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.mu.Lock()
		now := p.now()
		if !p.learnedAt.IsZero() && now.Sub(p.learnedAt) > learnedCapWindows*pacerWindow {
			p.cap, p.learnedAt = p.configuredCap, time.Time{} // quiet for long enough: whatever refused us has passed
		}
		p.prune(now)
		var delay time.Duration
		switch {
		case p.cap > 0 && len(p.starts) >= p.cap:
			delay = p.starts[0].Add(pacerWindow).Sub(now) + pacerBoundary
		case p.gap > 0 && !p.lastStart.IsZero():
			delay = p.gap - now.Sub(p.lastStart)
		}
		if delay <= 0 {
			p.lastStart = now
			p.starts = append(p.starts, now) // kept even with no cap, so a first 429 can learn one
			if extra := len(p.starts) - pacerKeptStarts; extra > 0 {
				p.starts = p.starts[extra:]
			}
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		if err := p.sleep(ctx, delay); err != nil {
			return err
		}
	}
}

// reportSuccess relaxes the gap a step toward full speed.
func (p *pacer) reportSuccess() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gap = max(0, p.gap-pacerRelease)
}

// reportRateLimited doubles the gap, or adopts the provider's retry-after when that is longer.
func (p *pacer) reportRateLimited(retryAfter time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.prune(now)
	// The refused request is among the starts: the ones before it are what the provider let through.
	if admitted := len(p.starts) - 1; admitted >= minLearnableCap && (p.cap == 0 || admitted < p.cap) {
		p.cap, p.learnedAt = admitted, now
	}
	doubled := pacerBaseGap
	if p.gap > 0 {
		doubled = min(pacerMaxGap, p.gap*2)
	}
	p.gap = min(pacerMaxGap, max(doubled, retryAfter))
}
