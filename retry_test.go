package lexq

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"0":                               0,
		"5":                               5 * time.Second,
		"  7\t":                           7 * time.Second,
		"007":                             7 * time.Second,
		"9223372036":                      9223372036 * time.Second,
		"9223372037":                      math.MaxInt64,
		strings.Repeat("9", 99):           math.MaxInt64,
		"Tue, 10 Nov 2026 00:00:05 GMT":   5 * time.Second,
		"Tuesday, 10-Nov-26 00:00:05 GMT": 5 * time.Second,
		"Tue Nov 10 00:00:05 2026":        5 * time.Second,
		"Tue Nov  1 00:00:05 2026":        0,
		"Thu, 01 Jan 1970 00:00:00 GMT":   0,
		// A leap second.
		"Tue, 10 Nov 2026 00:00:60 GMT": time.Minute,
		// 50 years ahead, 76 is 2076. Later than that, it is 1976.
		"Tuesday, 10-Nov-76 00:00:00 GMT": time.Date(2076, 11, 10, 0, 0, 0, 0, time.UTC).Sub(now),
		"Tuesday, 10-Nov-76 00:00:01 GMT": 0,
		"Friday, 01-Jan-77 00:00:00 GMT":  0,
	} {
		if got, ok := readRetryAfter(value, now); !ok || got != want {
			t.Errorf("%q gave %v and %v, want %v", value, got, ok, want)
		}
	}
	for _, value := range []string{
		"", "-1", "+1", "1.5", "5s", "soon", "\u0665",
		"Tue, 10 Nov 2026 24:00:00 GMT", "Tue, 10 Nov 2026 00:60:00 GMT", "Tue, 10 Nov 2026 00:00:61 GMT", "Tue, 31 Nov 2026 00:00:00 GMT",
		"Tue, 29 Feb 2026 00:00:00 GMT", "Tue, 00 Nov 2026 00:00:00 GMT", "Tue, 10 Nov 2026 00:00:05 UTC", "tue, 10 Nov 2026 00:00:05 GMT",
		"Tue, 10 Nov 2026 00:00:05 +0000", "Tue, 10 Nov 26 00:00:05 GMT", "10 Nov 2026 00:00:05 GMT", "Tue, 10 Nov 2026 00:00:05 GMT.", "Tue, 10 Nov 2026 00:00:05.5 GMT",
		"2026-11-10T00:00:05Z", "Tue, 10 nov 2026 00:00:05 GMT", "Tue, 1 Nov 2026 00:00:05 GMT", "Tue,  10 Nov 2026 00:00:05 GMT",
		"Tue Nov 1 00:00:05 2026", "Tue, 10-Nov-26 00:00:05 GMT", "Tuesday, 10 Nov 2026 00:00:05 GMT",
	} {
		if got, ok := readRetryAfter(value, now); ok {
			t.Errorf("%q gave %v", value, got)
		}
	}
}

func TestARandomWaitCoversItsRange(t *testing.T) {
	r := waitRange{10, 12}
	drawn := map[time.Duration]bool{}
	for range 1000 {
		drawn[r.draw()] = true
	}
	if len(drawn) != 3 || !drawn[10] || !drawn[11] || !drawn[12] {
		t.Errorf("got the waits %v, want 10, 11, and 12", drawn)
	}
}
