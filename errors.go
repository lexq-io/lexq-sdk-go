package lexq

import (
	"errors"
	"time"
)

// ErrInvalidArgument is the error that [NewClient] and [Execute] wrap when an argument or an
// option is out of range, or a required one is nil. It means a bug in the calling code, so the
// call sends nothing and the fallback does not run.
var ErrInvalidArgument = errors.New("lexq: invalid argument")

// invalidArgument is an error that wraps ErrInvalidArgument and says what is wrong.
type invalidArgument struct{ problem string }

func (e *invalidArgument) Error() string { return ErrInvalidArgument.Error() + ": " + e.problem }

func (e *invalidArgument) Unwrap() error { return ErrInvalidArgument }

// Reason says why a call ended with its fallback.
type Reason string

// The reasons a call ends with its fallback.
const (
	// ReasonBreakerOpen means that the circuit breaker is open, so nothing was sent.
	ReasonBreakerOpen Reason = "breaker_open"
	// ReasonInvalidInput means that the client refused to send the request, because of a value in
	// the facts or contexts or because of the idempotency key.
	ReasonInvalidInput Reason = "invalid_input"
	// ReasonDeadline means that the call's deadline, or that of its context, ran out before
	// LexQ's whole answer arrived.
	ReasonDeadline Reason = "deadline"
	// ReasonTimeout means that the last attempt did not get its whole answer within its own
	// timeout, which ended before the call's deadline, and no retry followed.
	ReasonTimeout Reason = "timeout"
	// ReasonConnection means that the last attempt could not connect, that its connection broke,
	// or that what came back was not an HTTP response the client can read.
	ReasonConnection Reason = "connection"
	// ReasonResponse means that an answer came back that is not a decision.
	ReasonResponse Reason = "response"
)

// Outcome says how a failed attempt ended.
type Outcome string

// The ways a failed attempt ends.
const (
	// OutcomeTimeout means that the whole answer did not arrive within the attempt's timeout.
	OutcomeTimeout Outcome = "timeout"
	// OutcomeConnection means that the attempt could not connect, that its connection broke, or
	// that what came back was not an HTTP response the client can read.
	OutcomeConnection Outcome = "connection"
	// OutcomeResponse means that an answer came back that is not a decision.
	OutcomeResponse Outcome = "response"
)

// Attempt is one failed attempt to reach LexQ. An attempt that gets a decision ends the call, so
// an [Error] never lists one.
type Attempt struct {
	Outcome Outcome
	// Status is the HTTP status of the answer when the outcome is [OutcomeResponse], and 0
	// otherwise.
	Status int
	// ErrorCode is LexQ's errorCode in the answer, or "" when the answer has none of the form the
	// client keeps.
	ErrorCode string
	// Duration is how long the attempt took.
	Duration time.Duration
}

// Error is why a call ended with its fallback. Branch on its Reason and its ErrorCode, not on its
// text, which can change. The text is one line and can include the message that LexQ sent. The
// client itself puts neither the API key, nor a value from the facts or contexts, nor a raw
// response body in it.
type Error struct {
	Reason Reason
	// Status is the HTTP status of the answer the call ended on when the reason is
	// [ReasonResponse], and 0 otherwise.
	Status int
	// ErrorCode is LexQ's errorCode in the answer the call ended on, or "". It has at most 32
	// characters: ASCII letters, digits, hyphens, and underscores. Compare it only as a whole.
	ErrorCode string
	// TraceID is the trace ID of the record that LexQ keeps of a failed execution in its
	// execution history, or "" when the answer the call ended on carries none, such as a 500 with
	// C-004. It has at most 64 characters: ASCII letters, digits, hyphens, and underscores. Store
	// it as you would the TraceID of a [Decision].
	TraceID string
	// Attempts lists every attempt in order. It is empty when the call made none.
	Attempts []Attempt
	// IdempotencyKey is the key the call used, or "" when the client refused the key the caller
	// gave. If LexQ finished the decision after all and it succeeded, repeating the call with this
	// key within 24 hours returns it, unless a fault on LexQ's side keeps LexQ from finding it.
	IdempotencyKey string

	message string
	cause   error
}

// Error returns the message of the error. It can include the message LexQ sent.
func (e *Error) Error() string { return e.message }

// Unwrap returns the error that stopped the request when the reason is [ReasonInvalidInput], and
// nil otherwise.
func (e *Error) Unwrap() error { return e.cause }
