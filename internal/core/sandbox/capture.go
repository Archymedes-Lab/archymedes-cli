package sandbox

import "fmt"

const (
	// OutputLimit is the most of one stream (stdout or stderr) a command's Result keeps: the
	// first half and the last half, with a line between them saying how many bytes were left out.
	// A program that prints without end therefore costs this much memory and no more.
	OutputLimit = 2 << 20
	// ReadLimit is the largest file ReadFile returns. A larger one is an error, never a cut file.
	ReadLimit = 16 << 20
	// markerReserve is room kept for the line that says how much was left out.
	markerReserve = 48
)

// capture keeps the head and the tail of what is written to it, within limit bytes in all.
type capture struct {
	limit   int
	headMax int
	tailMax int
	head    []byte
	tail    []byte
	dropped int64
}

func newCapture(limit int) *capture {
	if limit < 0 {
		limit = 0
	}
	c := &capture{limit: limit}
	room := limit
	if limit >= 4*markerReserve {
		room -= markerReserve
	}
	c.headMax = room / 2
	c.tailMax = room - c.headMax
	return c
}

// Write never fails and never keeps more than twice the tail's share beyond the head.
func (c *capture) Write(p []byte) (int, error) {
	n := len(p)
	if space := c.headMax - len(c.head); space > 0 {
		take := min(space, len(p))
		c.head = append(c.head, p[:take]...)
		p = p[take:]
	}
	if len(p) == 0 {
		return n, nil
	}
	if len(p) >= c.tailMax {
		c.dropped += int64(len(c.tail) + len(p) - c.tailMax)
		c.tail = append(c.tail[:0], p[len(p)-c.tailMax:]...)
		return n, nil
	}
	c.tail = append(c.tail, p...)
	if len(c.tail) > 2*c.tailMax {
		c.trim()
	}
	return n, nil
}

func (c *capture) trim() {
	if extra := len(c.tail) - c.tailMax; extra > 0 {
		c.dropped += int64(extra)
		c.tail = append(c.tail[:0], c.tail[extra:]...)
	}
}

// Omitted is how many bytes were written and not kept.
func (c *capture) Omitted() int64 {
	c.trim()
	return c.dropped
}

// Bytes is what was kept, at most limit bytes: everything when nothing was left out, otherwise
// the head, a line naming the number of bytes omitted, and the tail.
func (c *capture) Bytes() []byte {
	c.trim()
	out := make([]byte, 0, len(c.head)+len(c.tail)+markerReserve)
	out = append(out, c.head...)
	if c.dropped > 0 && c.limit >= 4*markerReserve {
		out = append(out, fmt.Sprintf("\n[... %d bytes omitted ...]\n", c.dropped)...)
	}
	return append(out, c.tail...)
}

func (c *capture) String() string { return string(c.Bytes()) }

// bound cuts text that is already in memory to limit, the way capture cuts a stream.
func bound(text string, limit int) (kept string, omitted int64) {
	if len(text) <= limit {
		return text, 0
	}
	c := newCapture(limit)
	_, _ = c.Write([]byte(text))
	return c.String(), c.Omitted()
}
