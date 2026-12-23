package lexq

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Execute sends the facts to a policy group and returns LexQ's decision, or the value that the
// fallback returns when the call fails. [Result.Decision] says which of the two came back.
//
// The fallback receives the [Error] that ended the call and returns the caller's own value, because
// only the caller knows which value is safe: a checkout can go ahead without a discount, but a
// transfer should wait. It runs for every failure, on the goroutine of the call and outside the
// deadline. When it returns an error, so does Execute.
//
// Execute returns an error of its own in two cases, and the fallback runs in neither. One is an
// argument or option that is out of range, or a nil context, client, fallback, or option: the error
// then wraps [ErrInvalidArgument]. The other is a context that is canceled: Execute then stops the
// attempt in flight and returns ctx.Err(). A context whose deadline passes does not cancel the call.
// The call ends with the fallback, as it does when its own deadline passes.
//
// Every attempt of a call sends the same Idempotency-Key and the same bytes. LexQ may still
// finish and bill a decision whose request went out before the call was canceled or ran out of
// time. Give the call your own key with [WithIdempotencyKey] to get that decision, if it
// succeeded, by repeating the call within 24 hours, unless a fault on LexQ's side keeps LexQ from
// finding it.
//
// The facts and the contexts can hold strings, bools, integers, floating-point numbers,
// [json.Number] and [math/big.Int] values, nil, maps with string keys, slices, arrays, and
// pointers to these. To send an exact amount, use a json.Number. A nil pointer goes out as null, a
// nil slice as an empty list, and a nil map as an empty object. Any other value, such as a struct,
// a []byte, or a [time.Time], ends the call with the fallback. So does a value that JSON cannot
// carry, such as NaN, and one that is nested deeper than LexQ takes.
func Execute[T any](ctx context.Context, client *Client, groupID string, facts map[string]any, fallback func(*Error) (T, error), options ...CallOption) (Result[T], error) {
	began := time.Now()
	switch {
	case ctx == nil:
		return Result[T]{}, &invalidArgument{"the context is nil"}
	case client == nil || client.calls == nil:
		return Result[T]{}, &invalidArgument{"the client must come from NewClient"}
	case fallback == nil:
		return Result[T]{}, &invalidArgument{"the fallback is nil"}
	}
	decision, failed, err := client.calls.execute(ctx, began, groupID, facts, options)
	if err != nil {
		return Result[T]{}, err
	}
	if decision != nil {
		return Result[T]{Source: SourceLexQ, decision: decision}, nil
	}
	value, err := fallback(failed)
	if err != nil {
		return Result[T]{}, err
	}
	return Result[T]{Source: SourceFallback, Value: value, Err: failed}, nil
}

// call is one call of Execute.
type call struct {
	*caller
	target         *url.URL
	idempotencyKey string
	body           []byte
	retries        bool
	// deadline is how long the call can take from its start, and end when it is over.
	deadline time.Duration
	end      time.Time
	// opened says that the last attempt had an open connection, and fresh that each later attempt
	// opens a new connection.
	opened, fresh bool
}

// execute returns LexQ's decision, the error for the fallback, or the error that Execute returns
// without the fallback.
func (c *caller) execute(ctx context.Context, began time.Time, groupID string, facts map[string]any, options []CallOption) (*Decision, *Error, error) {
	target, err := groupURL(c.baseURL, groupID)
	if err != nil {
		return nil, nil, err
	}
	settings := callSettings{limits: c.limits}
	for _, option := range options {
		if option == nil {
			return nil, nil, &invalidArgument{"an option is nil"}
		}
		if err := option.setCall(&settings); err != nil {
			return nil, nil, err
		}
	}
	if err := canceled(ctx); err != nil {
		return nil, nil, err
	}

	call := call{caller: c, target: target, retries: settings.retries, deadline: settings.deadline, end: began.Add(settings.deadline)}
	if end, ok := ctx.Deadline(); ok && end.Before(call.end) {
		call.deadline, call.end = end.Sub(began), end
	}
	if settings.idempotencyKey == nil {
		call.idempotencyKey = newKey()
	} else if refused := checkKey(*settings.idempotencyKey); refused != nil {
		// The error leaves the key out: such a key can hold a line break.
		return nil, refused.failure(""), nil
	} else {
		call.idempotencyKey = *settings.idempotencyKey
	}
	body, refused := writeBody(facts, settings.contexts)
	if refused != nil {
		return nil, refused.failure(call.idempotencyKey), nil
	}
	call.body = body

	if c.breaker == nil {
		return call.attempts(ctx)
	}
	ticket, ok := c.breaker.enter()
	if !ok {
		return nil, &Error{Reason: ReasonBreakerOpen, IdempotencyKey: call.idempotencyKey, message: "the circuit breaker is open, so the call did not reach LexQ"}, nil
	}
	// A call that made no attempt, was canceled, or panicked leaves the count alone.
	report := c.breaker.release
	defer func() { report(ticket) }()
	decision, failed, err := call.attempts(ctx)
	switch {
	case err != nil || failed != nil && len(failed.Attempts) == 0:
	case failed != nil && failed.countsForBreaker():
		report = c.breaker.failed
	default:
		report = c.breaker.answered
	}
	return decision, failed, err
}

// countsForBreaker reports whether a call that ended with this error adds one to the breaker's
// count. A P-003 does not: LexQ answered, and an action of one rule failed.
func (e *Error) countsForBreaker() bool {
	if e.Reason != ReasonResponse {
		return true
	}
	return e.Status >= http.StatusInternalServerError && e.Status < 600 && e.ErrorCode != codeActionFailed
}

// attempts sends the request until it gets a decision, fails in a way that gets no retry, is
// canceled, or runs out of time or attempts.
func (c *call) attempts(ctx context.Context) (*Decision, *Error, error) {
	var made []Attempt
	end := func(failed *Error) (*Decision, *Error, error) {
		failed.Attempts, failed.IdempotencyKey = made, c.idempotencyKey
		return nil, failed, nil
	}
	resent := false
	for {
		if err := canceled(ctx); err != nil {
			return nil, nil, err
		}
		started := time.Now()
		left := c.end.Sub(started)
		if left <= 0 {
			return end(c.outOfTime())
		}
		timeout := left
		if c.retries {
			timeout = min(left, c.attemptTimeout)
		}
		answer, timedOut, err := c.attempt(ctx, timeout)
		var failed *Error
		var attempt Attempt
		var retryAfter string
		switch {
		case err == nil:
			var decision *Decision
			if decision, failed = answer.read(); decision != nil {
				return decision, nil, nil
			}
			attempt = Attempt{Outcome: OutcomeResponse, Status: failed.Status, ErrorCode: failed.ErrorCode}
			retryAfter = answer.retryAfter
		case timedOut:
			attempt.Outcome = OutcomeTimeout
			failed = &Error{Reason: ReasonTimeout, message: fmt.Sprintf("LexQ did not answer within the %d ms attempt timeout", milliseconds(timeout))}
		default:
			attempt.Outcome = OutcomeConnection
			failed = &Error{Reason: ReasonConnection, message: "could not reach LexQ: " + failureName(err)}
		}
		attempt.Duration = time.Since(started)
		made = append(made, attempt)
		if err := canceled(ctx); err != nil {
			return nil, nil, err
		}
		if timedOut && (timeout == left || ctx.Err() != nil) {
			return end(c.outOfTime())
		}
		if !c.retries || len(made) == maxAttempts {
			return end(failed)
		}
		wait, again := retryWait(attempt, len(made), resent, retryAfter)
		if !again || wait >= time.Until(c.end) {
			return end(failed)
		}
		if mayHaveRun(attempt) {
			resent = true
			// From here on, another lost connection ends the call. An unused connection may already be
			// lost too, because of what broke this one or caused the 502 or 504, so each later attempt
			// opens its own. When no connection opened here, an unused one is the better choice.
			c.fresh = c.opened
		}
		sleep(ctx, wait)
	}
}

// attempt makes one attempt. timedOut says that no whole answer arrived before the timeout passed or
// the caller's context ended.
func (c *call) attempt(ctx context.Context, timeout time.Duration) (got *answer, timedOut bool, err error) {
	// The attempt has a timer of its own. With a context derived from the caller's, its end would
	// depend on the caller's ending at the deadline that it names.
	attempt, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	began := time.Now()
	got, used, err := c.sender.send(attempt, c.target, c.idempotencyKey, c.body, c.fresh)
	c.opened = used.open
	if err == nil {
		return got, false, nil
	}
	// A canceled attempt says nothing about its connection.
	if used.kept && canceled(ctx) == nil {
		c.sender.lost(began)
	}
	return nil, attempt.Err() != nil, err
}

func (c *call) outOfTime() *Error {
	message := "the deadline of the context passed before the call began"
	if c.deadline > 0 {
		message = fmt.Sprintf("LexQ did not answer within the %d ms deadline", milliseconds(c.deadline))
	}
	return &Error{Reason: ReasonDeadline, message: message}
}

func milliseconds(d time.Duration) int64 { return d.Round(time.Millisecond).Milliseconds() }

// canceled returns the error of a context that was canceled. A context whose deadline passed was
// not.
func canceled(ctx context.Context) error {
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// sleep waits, or returns early when the context ends.
func sleep(ctx context.Context, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// newKey returns a random UUID (version 4).
func newKey() string {
	var b [16]byte
	// Read fills the whole slice and never returns an error.
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// checkKey returns the refusal of an idempotency key that a header would not carry unchanged.
func checkKey(key string) *refusal {
	if key == "" {
		return &refusal{"the idempotency key is empty"}
	}
	if !printableASCII(key) || strings.HasPrefix(key, " ") || strings.HasSuffix(key, " ") {
		return &refusal{"the idempotency key must be printable ASCII with no space at either end, so a header carries it unchanged. Hash an ID that is not ASCII first"}
	}
	return nil
}
