package lexq

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// switchable answers with whatever responder is set last.
type switchable struct {
	atomic.Pointer[http.HandlerFunc]
}

func (s *switchable) set(respond http.HandlerFunc) { s.Store(&respond) }

func (s *switchable) answer(w http.ResponseWriter, r *http.Request) { (*s.Load())(w, r) }

// breakerTest is a client without retries, whose calls end as the responder set last says.
type breakerTest struct {
	*testing.T
	client *Client
	fake   *fakeLexQ
	lexq   switchable
}

func testBreaker(t *testing.T, options []ClientOption, test func(b *breakerTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		b := &breakerTest{T: t}
		b.client, b.fake = connect(t, answers(b.lexq.answer), append([]ClientOption{WithRetries(false)}, options...)...)
		test(b)
	})
}

// calls makes calls that end as the responder says, and fails the test unless each reached LexQ.
func (b *breakerTest) calls(count int, respond http.HandlerFunc, options ...CallOption) {
	b.Helper()
	b.lexq.set(respond)
	for range count {
		before := len(b.fake.requests())
		execute(b.T, b.client, options...)
		if len(b.fake.requests()) == before {
			b.Fatal("a call did not reach LexQ")
		}
	}
}

// wantOpen fails the test unless the breaker keeps a call from LexQ.
func (b *breakerTest) wantOpen() {
	b.Helper()
	before := len(b.fake.requests())
	if result := execute(b.T, b.client); ended(result) != "breaker_open after 0 attempts" || len(b.fake.requests()) != before {
		b.Errorf("the call ended with %s after %d requests, want an open breaker", ended(result), len(b.fake.requests())-before)
	}
}

func TestTheBreakerOpensAfterCountedCallsInARow(t *testing.T) {
	testBreaker(t, nil, func(b *breakerTest) {
		b.calls(5, fails(503, ""))
		began := time.Now()
		result := execute(b.T, b.client)
		if want := "the circuit breaker is open, so the call did not reach LexQ"; ended(result) != "breaker_open after 0 attempts" || result.Err.Error() != want || failure(result).IdempotencyKey == "" {
			b.Errorf("got %q with the key %q", result.Err, failure(result).IdempotencyKey)
		}
		if time.Since(began) != 0 {
			b.Errorf("an open breaker took %v", time.Since(began))
		}
		time.Sleep(10*time.Second - time.Nanosecond)
		b.wantOpen()
		time.Sleep(time.Nanosecond)
		b.calls(1, decides)
		b.calls(4, fails(503, ""))
		b.calls(1, decides)
	})
}

func TestTheBreakerCountsCallsAndNotAttempts(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreakerThreshold(2)}, func(b *breakerTest) {
		b.calls(1, fails(503, ""), WithRetries(true))
		b.calls(1, fails(503, ""), WithRetries(true))
		b.wantOpen()
	})
}

func TestWhatTheBreakerCounts(t *testing.T) {
	for name, counted := range map[string]http.HandlerFunc{
		"a deadline":              hangs,
		"a lost connection":       drops,
		"a 101":                   raw(101, ""),
		"a 500":                   fails(500, "C-004"),
		"a 501":                   raw(501, ""),
		"a 599":                   raw(599, ""),
		"a 502 that is HTML":      raw(502, "<html>"),
		"a 503 with SUCCESS":      raw(503, aDecision),
		"a 500 with I-002":        fails(500, codeKeyInUse),
		"a 500 with B-008":        fails(500, codeQuotaExceeded),
		"a 500 with no errorCode": raw(500, `{"result":"ERROR"}`),
		"a 500 with P-0031":       fails(500, "P-0031"),
		"a 500 with p-003":        fails(500, "p-003"),
	} {
		t.Run(name, func(t *testing.T) {
			testBreaker(t, []ClientOption{WithBreakerThreshold(2)}, func(b *breakerTest) {
				b.calls(2, counted)
				b.wantOpen()
			})
		})
	}
	t.Run("a connection that does not open", func(t *testing.T) {
		testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
			b.client.calls.sender.dial = func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("nothing listens")
			}
			if got := ended(execute(b.T, b.client)); got != "connection after 1 attempts" {
				b.Fatal(got)
			}
			b.wantOpen()
		})
	})
	t.Run("a timeout", func(t *testing.T) {
		testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
			b.calls(1, hangs, WithRetries(true), WithDeadline(time.Minute))
			b.wantOpen()
		})
	})
	t.Run("a deadline after an attempt that got an answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, _ := connect(t, answers(fails(503, ""), hangs), WithBreakerThreshold(1))
			for _, want := range []string{"deadline after 2 attempts", "breaker_open after 0 attempts"} {
				if got := ended(execute(t, client, WithDeadline(5*time.Second))); got != want {
					t.Errorf("the call ended with %s, want %s", got, want)
				}
			}
		})
	})
}

func TestWhatResetsTheBreakersCount(t *testing.T) {
	for name, reset := range map[string]http.HandlerFunc{
		"a decision":             decides,
		"P-003":                  fails(500, codeActionFailed),
		"P-003 on a 503":         fails(503, codeActionFailed),
		"a 400":                  fails(400, "P-015"),
		"a 429":                  fails(429, ""),
		"I-001":                  fails(409, codeKeySpent),
		"I-002":                  fails(409, codeKeyInUse),
		"a redirect":             raw(302, "", "Location", "/"),
		"a 200 that is not JSON": raw(200, "<html>"),
		"a 200 that is an error": fails(200, "P-015"),
		"a 600":                  raw(600, ""),
	} {
		t.Run(name, func(t *testing.T) {
			testBreaker(t, []ClientOption{WithBreakerThreshold(2)}, func(b *breakerTest) {
				for range 3 {
					b.calls(1, fails(503, ""))
					b.calls(1, reset)
				}
			})
		})
	}
}

func TestACallThatMakesNoAttemptLeavesTheCountAlone(t *testing.T) {
	for name, test := range map[string]struct {
		want string
		call func(b *breakerTest) Result[string]
	}{
		"a value the client does not send": {"invalid_input after 0 attempts", func(b *breakerTest) Result[string] {
			return executeWith(b.T, b.client, map[string]any{"a": struct{}{}})
		}},
		"an empty key": {"invalid_input after 0 attempts", func(b *breakerTest) Result[string] {
			return execute(b.T, b.client, WithIdempotencyKey(""))
		}},
		"a deadline that passed": {"deadline after 0 attempts", func(b *breakerTest) Result[string] {
			ctx, cancel := context.WithDeadline(b.Context(), time.Now())
			defer cancel()
			result, err := Execute(ctx, b.client, "g", nil, func(*Error) (string, error) { return "", nil })
			if err != nil {
				b.Fatal(err)
			}
			return result
		}},
	} {
		t.Run(name, func(t *testing.T) {
			testBreaker(t, []ClientOption{WithBreakerThreshold(2)}, func(b *breakerTest) {
				b.calls(1, fails(503, ""))
				if got := ended(test.call(b)); got != test.want {
					b.Fatal(got)
				}
				// The call neither added to the count nor set it back to zero.
				b.calls(1, fails(503, ""))
				b.wantOpen()
				// Nor does such a call use up the trial.
				time.Sleep(10 * time.Second)
				if got := ended(test.call(b)); got != test.want {
					b.Fatal(got)
				}
				b.calls(3, decides)
			})
		})
	}
}

func TestAnInvalidRequestIsNamedAsOneWhileTheBreakerIsOpen(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
		b.calls(1, fails(503, ""))
		if got := ended(execute(b.T, b.client, WithIdempotencyKey(""))); got != "invalid_input after 0 attempts" {
			b.Error(got)
		}
	})
}

func TestTheTrial(t *testing.T) {
	for _, test := range []struct {
		name   string
		answer http.HandlerFunc
		closes bool
	}{
		{"a decision closes the breaker", decides, true},
		{"an answer that does not count closes it", fails(400, "P-015"), true},
		{"P-003 closes it", fails(500, codeActionFailed), true},
		{"a 429 closes it", fails(429, ""), true},
		{"a counted failure opens it again", fails(503, ""), false},
		{"a deadline opens it again", hangs, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			testBreaker(t, []ClientOption{WithBreakerThreshold(2), WithBreakerCooldown(5 * time.Second)}, func(b *breakerTest) {
				b.calls(2, fails(503, ""))
				b.wantOpen()
				time.Sleep(5 * time.Second)
				// The trial takes at least a second, in which other calls get the fallback.
				b.lexq.set(after(time.Second, test.answer))
				trial := make(chan Result[string])
				go func() { trial <- execute(b.T, b.client, WithDeadline(2*time.Second)) }()
				synctest.Wait()
				b.wantOpen()
				if got := <-trial; len(b.fake.requests()) != 3 {
					b.Fatalf("the trial ended with %s after %d requests", ended(got), len(b.fake.requests()))
				}
				if test.closes {
					// Closed, the breaker counts from zero.
					b.calls(1, fails(503, ""))
					b.calls(1, decides)
					return
				}
				// The cool-down starts over when the trial ends.
				time.Sleep(5*time.Second - time.Nanosecond)
				b.wantOpen()
				time.Sleep(time.Nanosecond)
				b.calls(1, decides)
			})
		})
	}
}

func TestTheTrialGoesThroughWithItsRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(fails(503, ""), fails(503, ""), decides), WithBreakerThreshold(1))
		execute(t, client, WithRetries(false))
		time.Sleep(10 * time.Second)
		if got := ended(execute(t, client)); got != "decision" || len(fake.requests()) != 3 {
			t.Errorf("the trial ended with %s after %d requests", got, len(fake.requests()))
		}
	})
}

func TestACanceledTrialIsFreeForTheNextCall(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
		b.calls(1, fails(503, ""))
		time.Sleep(10 * time.Second)
		b.lexq.set(hangs)
		ctx, cancel := context.WithCancel(b.Context())
		time.AfterFunc(time.Second, cancel)
		if _, err := Execute(ctx, b.client, "g", nil, func(*Error) (string, error) { return "", nil }); err != context.Canceled {
			b.Fatal(err)
		}
		b.calls(1, decides)
		b.calls(1, decides)
	})
}

func TestACanceledCallLeavesTheCountAlone(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreakerThreshold(2)}, func(b *breakerTest) {
		b.calls(1, fails(503, ""))
		b.lexq.set(hangs)
		ctx, cancel := context.WithCancel(b.Context())
		time.AfterFunc(time.Second, cancel)
		Execute(ctx, b.client, "g", nil, func(*Error) (string, error) { return "", nil })
		b.calls(1, fails(503, ""))
		b.wantOpen()
	})
}

func TestACanceledContextSkipsTheFallbackEvenWhenNothingWouldGoOut(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
		b.calls(1, fails(503, ""))
		b.wantOpen()
		ctx, cancel := context.WithCancel(b.Context())
		cancel()
		for _, options := range [][]CallOption{nil, {WithIdempotencyKey("")}} {
			_, err := Execute(ctx, b.client, "g", nil, func(failed *Error) (string, error) {
				b.Errorf("the fallback ran with %v", failed)
				return "", nil
			}, options...)
			if err != context.Canceled {
				b.Errorf("the call returned %v, want %v", err, context.Canceled)
			}
		}
	})
}

// endings are the ways a call can end.
var endings = []string{"a decision", "a counted failure", "a cancellation"}

// early starts a call that ends in the given way after the given time, and then opens the breaker.
// The channel closes when that call ends.
func (b *breakerTest) early(takes time.Duration, ending string) <-chan struct{} {
	ctx, cancel := context.WithCancel(b.Context())
	switch ending {
	case "a decision":
		b.lexq.set(after(takes, decides))
	case "a counted failure":
		b.lexq.set(after(takes, fails(503, "")))
	case "a cancellation":
		b.lexq.set(hangs)
		time.AfterFunc(takes, cancel)
	}
	over := make(chan struct{})
	go func() {
		defer close(over)
		defer cancel()
		Execute(ctx, b.client, "g", nil, func(*Error) (string, error) { return "", nil }, WithDeadline(time.Minute))
	}()
	synctest.Wait()
	b.calls(1, fails(503, ""))
	return over
}

func TestAnEarlierCallThatEndsInTheCooldownChangesNothing(t *testing.T) {
	for _, ending := range endings {
		t.Run(ending, func(t *testing.T) {
			testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
				<-b.early(4*time.Second, ending)
				b.wantOpen()
				time.Sleep(6*time.Second - time.Nanosecond)
				b.wantOpen()
				time.Sleep(time.Nanosecond)
				b.calls(1, decides)
			})
		})
	}
}

func TestAnEarlierCallThatEndsDuringTheTrialLetsNoOtherTrialIn(t *testing.T) {
	for _, ending := range endings {
		t.Run(ending, func(t *testing.T) {
			testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
				early := b.early(12*time.Second, ending)
				time.Sleep(10 * time.Second)
				b.lexq.set(after(5*time.Second, decides))
				trial := make(chan Result[string])
				go func() { trial <- execute(b.T, b.client) }()
				<-early
				b.wantOpen()
				if got := ended(<-trial); got != "decision" {
					b.Fatalf("the trial ended with %s", got)
				}
				b.calls(1, decides)
			})
		})
	}
}

func TestEachClientHasItsOwnBreaker(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreakerThreshold(1)}, func(b *breakerTest) {
		b.calls(1, fails(503, ""))
		b.wantOpen()
		other, _ := connect(b.T, answers(decides), WithBreakerThreshold(1))
		if got := ended(execute(b.T, other)); got != "decision" {
			b.Error(got)
		}
	})
}

func TestTheBreakerCanBeTurnedOff(t *testing.T) {
	testBreaker(t, []ClientOption{WithBreaker(false), WithBreakerThreshold(1)}, func(b *breakerTest) {
		b.calls(20, fails(503, ""))
	})
}
