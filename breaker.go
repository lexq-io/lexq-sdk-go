package lexq

import (
	"sync"
	"time"
)

// breaker counts calls, opens when enough of them fail in a row, and after a cool-down lets one
// trial call through. It is safe to use from many goroutines at once.
type breaker struct {
	threshold int
	cooldown  time.Duration

	mu    sync.Mutex
	count int
	// open says that calls skip the network, and openedAt when the breaker last opened.
	open     bool
	openedAt time.Time
	// trying says that the trial call is running.
	trying bool
}

// ticket is a call's permission to go through the breaker. trial is true for the one call that
// tests LexQ after the cool-down.
type ticket struct{ trial bool }

// enter returns a ticket for a call that may go through, or false for one that must skip the
// network.
func (b *breaker) enter() (ticket, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return ticket{}, true
	}
	if b.trying || time.Since(b.openedAt) < b.cooldown {
		return ticket{}, false
	}
	b.trying = true
	return ticket{trial: true}, true
}

// failed notes that a call ended in a way that counts: as a deadline, timeout, or connection
// failure, or on a 5xx answer without P-003.
func (b *breaker) failed(t ticket) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.trial {
		b.trying = false
		b.openedAt = time.Now()
		return
	}
	b.count++
	if !b.open && b.count >= b.threshold {
		b.open = true
		b.openedAt = time.Now()
	}
}

// answered notes that a call got an answer that does not count. The count goes back to zero, and
// a trial closes the breaker.
func (b *breaker) answered(t ticket) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.count = 0
	if t.trial {
		b.trying = false
		b.open = false
	}
}

// release notes that a call made no attempt, was canceled, or panicked. The count stays, and a
// trial is free again for a later call.
func (b *breaker) release(t ticket) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.trial {
		b.trying = false
	}
}
