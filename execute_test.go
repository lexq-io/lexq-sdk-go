package lexq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// ended describes how a call ended: its reason, the status and code of its error, and its attempts.
func ended(result Result[string]) string {
	failed := failure(result)
	if failed == nil {
		return "decision"
	}
	text := string(failed.Reason)
	if failed.Status != 0 {
		text += fmt.Sprintf(" %d", failed.Status)
	}
	if failed.ErrorCode != "" {
		text += " " + failed.ErrorCode
	}
	return fmt.Sprintf("%s after %d attempts", text, len(failed.Attempts))
}

func TestACallThatGetsNoAnswerEndsAtItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(hangs))
		began := time.Now()
		result := execute(t, client)
		if got := time.Since(began); got != 15*time.Second {
			t.Errorf("the call took %v, want 15s", got)
		}
		if got := ended(result); got != "deadline after 2 attempts" || result.Source != SourceFallback || result.Value != "fallback" {
			t.Fatalf("the call ended with %s and %v", got, result.Value)
		}
		if want := "LexQ did not answer within the 15000 ms deadline"; result.Err.Error() != want {
			t.Errorf("got the message %q, want %q", result.Err, want)
		}
		first, second := failure(result).Attempts[0], failure(result).Attempts[1]
		if first.Outcome != OutcomeTimeout || first.Duration != 10*time.Second {
			t.Errorf("the first attempt ended with %s after %v, want a timeout after 10s", first.Outcome, first.Duration)
		}
		if second.Outcome != OutcomeTimeout || second.Duration < 4900*time.Millisecond || second.Duration > 4950*time.Millisecond {
			t.Errorf("the second attempt ended with %s after %v, want a timeout once the 15s are over", second.Outcome, second.Duration)
		}
		if got := len(fake.requests()); got != 2 {
			t.Errorf("LexQ got %d requests, want 2", got)
		}
	})
}

func TestDeadlines(t *testing.T) {
	for _, test := range []struct {
		name    string
		client  []ClientOption
		call    []CallOption
		context time.Duration
		want    time.Duration
		ended   string
	}{
		{"the client's", []ClientOption{WithDeadline(3 * time.Second)}, nil, 0, 3 * time.Second, "deadline after 1 attempts"},
		{"the call's over the client's", []ClientOption{WithDeadline(3 * time.Second)}, []CallOption{WithDeadline(4 * time.Second)}, 0, 4 * time.Second, "deadline after 1 attempts"},
		{"the whole deadline for one attempt without retries", nil, []CallOption{WithRetries(false)}, 0, 15 * time.Second, "deadline after 1 attempts"},
		{"the context's when it is earlier", nil, nil, 2 * time.Second, 2 * time.Second, "deadline after 1 attempts"},
		{"the call's when the context's is later", nil, []CallOption{WithDeadline(4 * time.Second)}, time.Minute, 4 * time.Second, "deadline after 1 attempts"},
		{"the attempt timeout when it used up the one retry", nil, []CallOption{WithDeadline(time.Minute)}, 0, 20 * time.Second, "timeout after 2 attempts"},
		{"a shorter attempt timeout", []ClientOption{WithAttemptTimeout(time.Second)}, nil, 0, 2 * time.Second, "timeout after 2 attempts"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, _ := connect(t, answers(hangs), test.client...)
				ctx := t.Context()
				if test.context != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, test.context)
					defer cancel()
				}
				began := time.Now()
				result, err := Execute(ctx, client, "g", nil, func(*Error) (string, error) { return "", nil }, test.call...)
				if err != nil {
					t.Fatal(err)
				}
				took := time.Since(began)
				if failed := failure(result); failed != nil && failed.Reason == ReasonTimeout {
					// The wait before the second attempt.
					took -= took % time.Second
				}
				if got := ended(result); got != test.ended || took != test.want {
					t.Errorf("the call ended with %s after %v, want %s after %v", got, took, test.ended, test.want)
				}
			})
		})
	}
}

func TestTheLongestDurations(t *testing.T) {
	const longest = math.MaxInt64
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(fails(503, ""), decides), WithDeadline(longest), WithAttemptTimeout(longest), WithBreakerCooldown(longest))
		for _, retries := range []bool{true, false} {
			if result := execute(t, client, WithRetries(retries)); result.Err != nil {
				t.Errorf("with retries set to %v, the call ended with %s", retries, ended(result))
			}
		}
	})
}

func TestAContextWhoseDeadlinePassedSendsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides))
		ctx, cancel := context.WithDeadline(t.Context(), time.Now())
		defer cancel()
		result, err := Execute(ctx, client, "g", nil, func(*Error) (string, error) { return "fallback", nil })
		if err != nil || ended(result) != "deadline after 0 attempts" || len(fake.requests()) != 0 {
			t.Errorf("the call ended with %v and %s after %d requests", err, ended(result), len(fake.requests()))
		}
	})
}

// wrongContext names another deadline than the one that ends it, as when the machine's clock was
// set.
type wrongContext struct {
	context.Context
	named time.Time
}

func (c wrongContext) Deadline() (time.Time, bool) { return c.named, true }

func TestAContextThatDoesNotEndAtTheDeadlineItNames(t *testing.T) {
	// In a bubble, no time would pass between two looks at the clock, which can hide that an
	// attempt waits for the end of the caller's context.
	server := httptest.NewServer(&fakeLexQ{responders: answers(hangs)})
	defer server.Close()
	client := newClient(t, WithBaseURL(server.URL))
	for ends, named := range map[time.Duration]time.Duration{100 * time.Millisecond: 3 * time.Second, 3 * time.Second: 100 * time.Millisecond} {
		ctx, cancel := context.WithTimeout(t.Context(), ends)
		defer cancel()
		began := time.Now()
		result, err := Execute(wrongContext{ctx, began.Add(named)}, client, "g", nil, func(*Error) (string, error) { return "fallback", nil })
		if took := time.Since(began); err != nil || ended(result) != "deadline after 1 attempts" || took > 2*time.Second {
			t.Errorf("with a context that ends after %v and names %v, the call ended with %v and %s after %v", ends, named, err, ended(result), took)
		}
	}
}

func TestTheTimeoutCoversTheWholeBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "200")
			for range 200 {
				if _, err := w.Write([]byte(" ")); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
			}
		}))
		began := time.Now()
		result := execute(t, client, WithDeadline(time.Second))
		if got := ended(result); got != "deadline after 1 attempts" || time.Since(began) != time.Second {
			t.Errorf("the call ended with %s after %v", got, time.Since(began))
		}
	})
}

func TestADecisionAfterATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(hangs, decides))
		result := execute(t, client)
		if decision, ok := result.Decision(); !ok || decision.TraceID != "trace-1" || result.Source != SourceLexQ || result.Err != nil {
			t.Errorf("got %v", result)
		}
	})
}

// waits returns the time from the first request to the second, from the second to the third, and
// so on, when every one was answered at once.
func waits(requests []received) []time.Duration {
	var between []time.Duration
	for i := 1; i < len(requests); i++ {
		between = append(between, requests[i].at.Sub(requests[i-1].at))
	}
	return between
}

func TestRetries(t *testing.T) {
	ms := func(shortest, longest int) waitRange {
		return waitRange{time.Duration(shortest) * time.Millisecond, time.Duration(longest) * time.Millisecond}
	}
	exactly := func(seconds int) waitRange { return ms(seconds*1000, seconds*1000) }
	long := WithDeadline(time.Hour)
	for _, test := range []struct {
		name    string
		answers []http.HandlerFunc
		options []CallOption
		waits   []waitRange
		ended   string
	}{
		{"502 once", answers(fails(502, "X-001")), nil, []waitRange{ms(50, 100)}, "response 502 X-001 after 2 attempts"},
		{"504 once", answers(raw(504, "")), nil, []waitRange{ms(50, 100)}, "response 504 after 2 attempts"},
		{"a lost connection once", answers(drops), nil, []waitRange{ms(50, 100)}, "connection after 2 attempts"},
		{"a 429 leaves the one retry", answers(fails(429, "", "Retry-After", "1"), fails(502, ""), decides), nil, []waitRange{exactly(1), ms(100, 200)}, "decision"},
		{"I-002 leaves it", answers(fails(409, codeKeyInUse), drops, decides), nil, []waitRange{ms(1000, 1500), ms(100, 200)}, "decision"},
		{"I-002 after a 504", answers(raw(504, ""), fails(409, codeKeyInUse), decides), nil, []waitRange{ms(50, 100), ms(1000, 1500)}, "decision"},
		{"a 429 after a 503 and a 502", answers(fails(503, ""), fails(502, ""), fails(429, "", "Retry-After", "1"), decides), nil, []waitRange{ms(50, 100), ms(100, 200), exactly(1)}, "decision"},
		{"503 up to four attempts", answers(fails(503, "")), nil, []waitRange{ms(50, 100), ms(100, 200), ms(200, 400)}, "response 503 after 4 attempts"},
		{"503 leaves the one retry", answers(fails(503, ""), fails(502, ""), fails(503, ""), decides), nil, []waitRange{ms(50, 100), ms(100, 200), ms(200, 400)}, "decision"},
		{"502 after a 503 after a 502", answers(fails(502, ""), fails(503, ""), fails(502, "")), nil, []waitRange{ms(50, 100), ms(100, 200)}, "response 502 after 3 attempts"},
		{"429 without Retry-After", answers(fails(429, "C-007")), nil, []waitRange{ms(1000, 1500), ms(1000, 1500), ms(1000, 1500)}, "response 429 C-007 after 4 attempts"},
		{"429 with seconds", answers(fails(429, "", "Retry-After", "2"), decides), nil, []waitRange{exactly(2)}, "decision"},
		{"429 with a date", answers(fails(429, "", "Retry-After", "Sat, 01 Jan 2000 00:00:07 GMT"), decides), nil, []waitRange{exactly(7)}, "decision"},
		{"429 with a Retry-After of another form", answers(fails(429, "", "Retry-After", "soon"), decides), nil, []waitRange{ms(1000, 1500)}, "decision"},
		{"429 past the deadline", answers(fails(429, "", "Retry-After", "15")), nil, nil, "response 429 after 1 attempts"},
		{"429 with a Retry-After longer than time.Duration holds", answers(fails(429, "", "Retry-After", "99999999999999999999")), []CallOption{long}, nil, "response 429 after 1 attempts"},
		{"Retry-After counts for no other status", answers(fails(503, "", "Retry-After", "9999"), decides), nil, []waitRange{ms(50, 100)}, "decision"},
		{"I-002", answers(fails(409, codeKeyInUse)), nil, []waitRange{ms(1000, 1500), ms(1000, 1500), ms(1000, 1500)}, "response 409 I-002 after 4 attempts"},
		{"I-002 with a 400 or a 502", answers(fails(502, codeKeyInUse), fails(400, codeKeyInUse), decides), nil, []waitRange{ms(1000, 1500), ms(1000, 1500)}, "decision"},
		{"I-002 with a 500 or a 503", answers(fails(500, codeKeyInUse), fails(503, codeKeyInUse), decides), nil, []waitRange{ms(1000, 1500), ms(1000, 1500)}, "decision"},
		{"I-002 with a 200, a 302, or a 504", answers(fails(200, codeKeyInUse), fails(302, codeKeyInUse), fails(504, codeKeyInUse), decides), nil, []waitRange{ms(1000, 1500), ms(1000, 1500), ms(1000, 1500)}, "decision"},
		{"I-002 with a 502 leaves the one retry", answers(fails(502, codeKeyInUse), drops, decides), nil, []waitRange{ms(1000, 1500), ms(100, 200)}, "decision"},
		{"I-002 with Retry-After", answers(fails(409, codeKeyInUse, "Retry-After", "9"), decides), nil, []waitRange{ms(1000, 1500)}, "decision"},
		{"I-002 in small letters", answers(fails(409, "i-002")), nil, nil, "response 409 i-002 after 1 attempts"},
		{"a code that begins with I-002", answers(fails(409, "I-0021")), nil, nil, "response 409 I-0021 after 1 attempts"},
		{"a code that ends with I-002", answers(fails(409, "AI-002")), nil, nil, "response 409 AI-002 after 1 attempts"},
		{"codes that resemble those the table names", answers(fails(503, "P-0031"), fails(503, "p-003"), fails(503, "B-001"), decides), nil, []waitRange{ms(50, 100), ms(100, 200), ms(200, 400)}, "decision"},
		{"a wait that ends at the deadline", answers(fails(429, "", "Retry-After", "1")), []CallOption{WithDeadline(time.Second)}, nil, "response 429 after 1 attempts"},
		{"a second wait past the deadline", answers(fails(429, "", "Retry-After", "1")), []CallOption{WithDeadline(1500 * time.Millisecond)}, []waitRange{exactly(1)}, "response 429 after 2 attempts"},
		{"none when they are off", answers(fails(503, "")), []CallOption{WithRetries(false)}, nil, "response 503 after 1 attempts"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fake := connect(t, test.answers)
				if got := ended(execute(t, client, test.options...)); got != test.ended {
					t.Errorf("the call ended with %s, want %s", got, test.ended)
				}
				waited := waits(fake.requests())
				if len(waited) != len(test.waits) {
					t.Fatalf("the client waited %v, want %d waits", waited, len(test.waits))
				}
				for i, wait := range waited {
					if wait < test.waits[i].shortest || wait > test.waits[i].longest {
						t.Errorf("wait %d took %v, want %v to %v", i+1, wait, test.waits[i].shortest, test.waits[i].longest)
					}
				}
			})
		})
	}
}

func TestAttemptsThatLexQMayHaveRunShareOneRetry(t *testing.T) {
	failures := []struct {
		name    string
		respond http.HandlerFunc
		takes   time.Duration
		ended   string
	}{
		{"a timeout", hangs, 10 * time.Second, "timeout"},
		{"a lost connection", drops, 0, "connection"},
		{"a 502", fails(502, ""), 0, "response 502"},
		{"a 504", fails(504, ""), 0, "response 504"},
	}
	for _, first := range failures {
		for _, second := range failures {
			t.Run(first.name+", then "+second.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client, fake := connect(t, answers(first.respond, second.respond, decides))
					if got, want := ended(execute(t, client, WithDeadline(time.Minute))), second.ended+" after 2 attempts"; got != want {
						t.Fatalf("the call ended with %s, want %s", got, want)
					}
					if wait := waits(fake.requests())[0] - first.takes; wait < 50*time.Millisecond || wait > 100*time.Millisecond {
						t.Errorf("the client waited %v, want 50ms to 100ms", wait)
					}
				})
			})
		}
	}
}

func TestAnswersThatGetNoRetry(t *testing.T) {
	type answer struct {
		status int
		code   string
	}
	once := []answer{{400, "I-003"}, {401, "A-003"}, {403, "P-009"}, {404, "P-001"}}
	for _, code := range []string{codeKeySpent, codeQuotaExceeded, codeActionFailed} {
		for _, status := range []int{400, 403, 409, 429, 500, 502, 503, 504} {
			once = append(once, answer{status, code})
		}
	}
	// The 200 carries an error.
	for _, status := range []int{200, 400, 401, 403, 404, 408, 409, 413, 415, 422, 500, 501, 505, 599} {
		once = append(once, answer{status, ""})
	}
	for _, each := range once {
		synctest.Test(t, func(t *testing.T) {
			client, _ := connect(t, answers(fails(each.status, each.code)))
			result := execute(t, client)
			if failed := failure(result); len(failed.Attempts) != 1 || failed.Status != each.status || failed.ErrorCode != each.code {
				t.Errorf("%d %s ended with %s", each.status, each.code, ended(result))
			}
		})
	}
}

func TestRetriesCanBeTurnedOffAndOn(t *testing.T) {
	for _, test := range []struct {
		client, call []bool
		attempts     int
	}{
		{nil, nil, 4},
		{[]bool{false}, nil, 1},
		{[]bool{false}, []bool{true}, 4},
		{[]bool{true}, []bool{false}, 1},
	} {
		synctest.Test(t, func(t *testing.T) {
			var clientOptions []ClientOption
			for _, retries := range test.client {
				clientOptions = append(clientOptions, WithRetries(retries))
			}
			var callOptions []CallOption
			for _, retries := range test.call {
				callOptions = append(callOptions, WithRetries(retries))
			}
			client, _ := connect(t, answers(fails(503, "")), clientOptions...)
			if got := len(failure(execute(t, client, callOptions...)).Attempts); got != test.attempts {
				t.Errorf("with the client's %v and the call's %v, the call made %d attempts, want %d", test.client, test.call, got, test.attempts)
			}
		})
	}
}

func TestEveryAttemptSendsTheSameKeyAndBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The attempt after the 502 goes out on a connection of its own.
		client, fake := connect(t, answers(fails(503, ""), fails(502, ""), decides))
		facts := map[string]any{"b": 1, "a": []any{map[string]any{"z": 0.1, "y": "\u2028"}}, "c": nil}
		executeWith(t, client, facts, WithContexts(map[string]any{"trafficKey": "k"}))
		executeWith(t, client, facts, WithIdempotencyKey("checkout-1"))
		requests := fake.requests()
		if len(requests) != 4 {
			t.Fatalf("LexQ got %d requests, want 4", len(requests))
		}
		key := requests[0].Header.Get("Idempotency-Key")
		if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(key) {
			t.Errorf("the client made the key %q, want a UUID of version 4", key)
		}
		for _, request := range requests[1:3] {
			if request.Header.Get("Idempotency-Key") != key || request.body != requests[0].body {
				t.Errorf("an attempt sent %q and %s, want %q and %s", request.Header.Get("Idempotency-Key"), request.body, key, requests[0].body)
			}
		}
		if got := requests[3].Header.Get("Idempotency-Key"); got != "checkout-1" {
			t.Errorf("the client sent the key %q, want the caller's", got)
		}
	})
}

func TestEachCallGetsItsOwnKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides))
		execute(t, client)
		execute(t, client)
		if requests := fake.requests(); requests[0].Header.Get("Idempotency-Key") == requests[1].Header.Get("Idempotency-Key") {
			t.Error("two calls sent the same key")
		}
	})
}

func TestTheErrorListsEveryAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(hangs, fails(503, "X-001"), fails(429, "C-007", "Retry-After", "0"), after(20*time.Millisecond, drops)))
		failed := failure(execute(t, client))
		want := []Attempt{
			{Outcome: OutcomeTimeout, Duration: 10 * time.Second},
			{Outcome: OutcomeResponse, Status: 503, ErrorCode: "X-001"},
			{Outcome: OutcomeResponse, Status: 429, ErrorCode: "C-007"},
			{Outcome: OutcomeConnection, Duration: 20 * time.Millisecond},
		}
		if !slices.Equal(failed.Attempts, want) {
			t.Errorf("got the attempts %v, want %v", failed.Attempts, want)
		}
		if failed.IdempotencyKey != fake.requests()[0].Header.Get("Idempotency-Key") {
			t.Errorf("the error has the key %q, which is not the one the call sent", failed.IdempotencyKey)
		}
	})
}

func TestTheErrorKeepsNothingOfAnEarlierAnswer(t *testing.T) {
	earlier := raw(503, `{"result":"ERROR","errorCode":"X-001","message":"m","data":{"traceId":"t"}}`)
	for _, test := range []struct {
		then     http.HandlerFunc
		deadline time.Duration
		want     string
	}{
		{hangs, 5 * time.Second, "deadline after 2 attempts"},
		{hangs, time.Minute, "timeout after 3 attempts"},
		{drops, time.Minute, "connection after 3 attempts"},
		{fails(400, "P-015"), time.Minute, "response 400 P-015 after 2 attempts"},
	} {
		synctest.Test(t, func(t *testing.T) {
			client, _ := connect(t, answers(earlier, test.then))
			result := execute(t, client, WithDeadline(test.deadline), WithIdempotencyKey("key-1"))
			if failed := failure(result); ended(result) != test.want || failed.TraceID != "" || failed.IdempotencyKey != "key-1" {
				t.Errorf("the call ended with %s, the trace ID %q, and the key %q, want %s, none, and key-1", ended(result), failed.TraceID, failed.IdempotencyKey, test.want)
			}
		})
	}
}

func TestTheClientLogsNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	output, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	defer func(stdout, stderr *os.File, logged io.Writer) {
		os.Stdout, os.Stderr = stdout, stderr
		log.SetOutput(logged)
	}(os.Stdout, os.Stderr, log.Writer())
	// The default logger of log/slog writes through that of log.
	os.Stdout, os.Stderr = output, output
	log.SetOutput(output)
	synctest.Test(t, func(t *testing.T) {
		twice := func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			io.WriteString(conn, strings.Repeat(decisionText("t", ""), 2))
		}
		client, _ := connect(t, answers(twice, decides, fails(400, "P-015"), raw(401, ""), drops, drops, hangs), WithBreakerThreshold(2))
		for _, want := range []string{"decision", "decision", "response 400 P-015 after 1 attempts", "response 401 after 1 attempts", "connection after 2 attempts", "deadline after 2 attempts", "breaker_open after 0 attempts"} {
			if got := ended(executeWith(t, client, map[string]any{"a": 1})); got != want {
				t.Errorf("the call ended with %s, want %s", got, want)
			}
		}
		if got := ended(executeWith(t, client, map[string]any{"a": func() {}})); got != "invalid_input after 0 attempts" {
			t.Errorf("the call ended with %s", got)
		}
	})
	if written, err := os.ReadFile(path); err != nil || len(written) > 0 {
		t.Errorf("the client wrote %q, and reading it gave %v", written, err)
	}
}

func TestTheFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(fails(400, "P-015")))
		var got *Error
		result, err := Execute(t.Context(), client, "g", nil, func(failed *Error) (int, error) {
			got = failed
			// The deadline does not cover the fallback.
			time.Sleep(time.Minute)
			return 7, nil
		})
		if err != nil || result.Source != SourceFallback || result.Value != 7 || result.Err != got {
			t.Errorf("got %v and %+v", err, result)
		}
		if failed, ok := errors.AsType[*Error](result.Err); !ok || failed != got {
			t.Errorf("errors.AsType gave %v, want the error the fallback received", failed)
		}
		if decision, ok := result.Decision(); ok || decision != nil {
			t.Errorf("the fallback's result holds the decision %v", decision)
		}

		failure := errors.New("no value")
		if _, err := Execute(t.Context(), client, "g", nil, func(*Error) (int, error) { return 1, failure }); err != failure {
			t.Errorf("got the error %v, want the fallback's own", err)
		}

		// The fallback runs on the goroutine of the call, so its panic reaches the caller.
		defer func() {
			if got := recover(); got != failure {
				t.Errorf("recovered %v, want the fallback's panic", got)
			}
		}()
		_, _ = Execute(t.Context(), client, "g", nil, func(*Error) (int, error) { panic(failure) })
	})
}

func TestCancellation(t *testing.T) {
	for _, test := range []struct {
		name    string
		answers []http.HandlerFunc
		after   time.Duration
		sent    int
	}{
		{"before the call", answers(decides), 0, 0},
		{"during an attempt", answers(hangs), time.Second, 1},
		{"in the middle of an answer", answers(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"result":"SUCCESS",`)
			w.(http.Flusher).Flush()
			hangs(w, r)
		}), time.Second, 1},
		{"during a wait", answers(fails(429, "", "Retry-After", "5")), time.Second, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fake := connect(t, test.answers)
				ctx, cancel := context.WithCancel(t.Context())
				if test.after == 0 {
					cancel()
				} else {
					time.AfterFunc(test.after, cancel)
				}
				began := time.Now()
				_, err := Execute(ctx, client, "g", nil, func(*Error) (string, error) {
					t.Error("the fallback ran")
					return "", nil
				})
				if err != context.Canceled || time.Since(began) != test.after {
					t.Errorf("the call returned %v after %v, want %v after %v", err, time.Since(began), context.Canceled, test.after)
				}
				synctest.Wait()
				if got := len(fake.requests()); got != test.sent {
					t.Errorf("LexQ got %d requests, want %d", got, test.sent)
				}
			})
		})
	}
}

// lateContext is canceled from the moment that over is set, but closes no channel to say so.
type lateContext struct {
	context.Context
	over atomic.Bool
}

func (c *lateContext) Err() error {
	if c.over.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

func TestADecisionThatArrivedBeforeTheCancellationIsReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := &lateContext{Context: t.Context()}
		client, _ := connect(t, answers(func(w http.ResponseWriter, r *http.Request) {
			ctx.over.Store(true)
			decides(w, r)
		}))
		result, err := Execute(ctx, client, "g", nil, func(*Error) (string, error) { return "", nil })
		if _, ok := result.Decision(); !ok || err != nil {
			t.Errorf("got %v and %v, want the decision", result, err)
		}
	})
}

func TestACanceledAttemptClosesItsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		closed := false
		client, _ := connect(t, answers(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			closed = true
		}))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		time.AfterFunc(time.Millisecond, cancel)
		Execute(ctx, client, "g", nil, func(*Error) (string, error) { return "", nil })
		synctest.Wait()
		if !closed {
			t.Error("LexQ still waits for the canceled call")
		}
	})
}

func TestInvalidArguments(t *testing.T) {
	client := newClient(t)
	fallback := func(*Error) (string, error) {
		t.Error("the fallback ran")
		return "", nil
	}
	for name, call := range map[string]func() (Result[string], error){
		"a nil context": func() (Result[string], error) {
			//lint:ignore SA1012 the test passes the nil context on purpose
			return Execute(nil, client, "g", nil, fallback)
		},
		"a nil client":            func() (Result[string], error) { return Execute(t.Context(), nil, "g", nil, fallback) },
		"a zero client":           func() (Result[string], error) { return Execute(t.Context(), &Client{}, "g", nil, fallback) },
		"a nil fallback":          func() (Result[string], error) { return Execute[string](t.Context(), client, "g", nil, nil) },
		"an empty group ID":       func() (Result[string], error) { return Execute(t.Context(), client, "", nil, fallback) },
		"the group ID .":          func() (Result[string], error) { return Execute(t.Context(), client, ".", nil, fallback) },
		"the group ID ..":         func() (Result[string], error) { return Execute(t.Context(), client, "..", nil, fallback) },
		"a group ID not in UTF-8": func() (Result[string], error) { return Execute(t.Context(), client, "g\xff", nil, fallback) },
		"a surrogate in a group ID": func() (Result[string], error) {
			return Execute(t.Context(), client, "g\xed\xa0\x80", nil, fallback)
		},
		"a nil option": func() (Result[string], error) { return Execute(t.Context(), client, "g", nil, fallback, nil) },
		"a deadline of 0": func() (Result[string], error) {
			return Execute(t.Context(), client, "g", nil, fallback, WithDeadline(0))
		},
		"a negative deadline": func() (Result[string], error) {
			return Execute(t.Context(), client, "g", nil, fallback, WithDeadline(-1))
		},
	} {
		if result, err := call(); !errors.Is(err, ErrInvalidArgument) || result != (Result[string]{}) {
			t.Errorf("%s gave %v and %v, want ErrInvalidArgument", name, result, err)
		}
	}
}
