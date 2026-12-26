package lexq

import (
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Client calls the LexQ execution API. A service creates one client and shares it: a client is
// safe to use from many goroutines at once, and its calls share one circuit breaker and the
// connections it keeps open. Create one with [NewClient]. The zero Client makes no calls.
type Client struct {
	// calls is a pointer, so that a copy of a Client shares the breaker and the connections.
	calls *caller
}

// caller holds what the calls of one client share.
type caller struct {
	baseURL string
	sender  *sender
	// breaker is nil when the breaker is off.
	breaker        *breaker
	attemptTimeout time.Duration
	limits         limits
}

// limits are the settings that a call can change for itself.
type limits struct {
	deadline time.Duration
	retries  bool
}

// clientSettings are what the options of NewClient set.
type clientSettings struct {
	limits
	baseURL          string
	attemptTimeout   time.Duration
	breaker          bool
	breakerThreshold int
	breakerCooldown  time.Duration
}

// callSettings are what the options of Execute set.
type callSettings struct {
	limits
	contexts       map[string]any
	idempotencyKey *string
}

// ClientOption is an option of [NewClient].
type ClientOption interface {
	setClient(*clientSettings) error
}

// CallOption is an option of [Execute].
type CallOption interface {
	setCall(*callSettings) error
}

// Option is an option of both [NewClient] and [Execute]. Given to Execute, it holds for that call
// and wins over the client's.
type Option interface {
	ClientOption
	CallOption
}

type clientOption func(*clientSettings) error

func (set clientOption) setClient(s *clientSettings) error { return set(s) }

type callOption func(*callSettings) error

func (set callOption) setCall(s *callSettings) error { return set(s) }

type limitOption func(*limits) error

func (set limitOption) setClient(s *clientSettings) error { return set(&s.limits) }

func (set limitOption) setCall(s *callSettings) error { return set(&s.limits) }

// WithDeadline sets how long a call can take, 15 seconds by default. Nothing turns the deadline
// off. It covers every attempt and every wait between attempts, but not the fallback. A call that
// finds no open connection free opens one in that time too. When the context of a call has an
// earlier deadline, that one holds.
func WithDeadline(deadline time.Duration) Option {
	return limitOption(func(l *limits) error {
		l.deadline = deadline
		return positive("the deadline", deadline)
	})
}

// WithRetries turns retries on or off. They are on by default. With retries off, a call makes one
// attempt, which has the whole deadline.
//
// With retries on, a call makes up to 4 attempts. LexQ may have run an attempt that timed out, lost
// its connection, or got a 502 or 504, so a call sends only one such attempt again. One that could
// not connect, or that got back something other than an HTTP answer the client can read, counts as
// such an attempt. One that got a 503 is sent again each time. Before these retries the call waits
// a random time: 50 to 100 ms after the first attempt, 100 to 200 ms after the second, and 200 to
// 400 ms after the third. After a 429 it waits as long as Retry-After asks, and without one, or
// after I-002, 1 to 1.5 seconds. It does not try again when the wait would pass the deadline, or
// after I-001, B-008, P-003, or any other answer.
func WithRetries(retries bool) Option {
	return limitOption(func(l *limits) error {
		l.retries = retries
		return nil
	})
}

// WithBaseURL sets the URL that calls go to, https://api.lexq.io by default. A path in it stays in
// front of the path of the API. It cannot hold credentials, a query, or a fragment. Plain http is
// accepted only for localhost, 127.0.0.1, and [::1].
func WithBaseURL(baseURL string) ClientOption {
	return clientOption(func(s *clientSettings) error {
		s.baseURL = baseURL
		return nil
	})
}

// WithAttemptTimeout sets how long one attempt can take, up to the last byte of its answer, while
// retries are on, 10 seconds by default. An attempt that hangs then leaves time for another. The
// timeout is cut to the time left before the deadline.
func WithAttemptTimeout(timeout time.Duration) ClientOption {
	return clientOption(func(s *clientSettings) error {
		s.attemptTimeout = timeout
		return positive("the attempt timeout", timeout)
	})
}

// WithBreaker turns the circuit breaker on or off. It is on by default.
func WithBreaker(breaker bool) ClientOption {
	return clientOption(func(s *clientSettings) error {
		s.breaker = breaker
		return nil
	})
}

// WithBreakerThreshold sets how many counted calls in a row open the circuit breaker, 5 by default.
// A call that made an attempt counts when it ends with [ReasonDeadline], [ReasonTimeout],
// [ReasonConnection], or a 5xx without P-003. A call that ends with any other answer, such as a
// decision, sets the count back to zero.
func WithBreakerThreshold(threshold int) ClientOption {
	return clientOption(func(s *clientSettings) error {
		s.breakerThreshold = threshold
		if threshold < 1 {
			return &invalidArgument{"the breaker threshold must be at least 1"}
		}
		return nil
	})
}

// WithBreakerCooldown sets how long the circuit breaker stays open before it lets a trial call
// through, 10 seconds by default.
func WithBreakerCooldown(cooldown time.Duration) ClientOption {
	return clientOption(func(s *clientSettings) error {
		s.breakerCooldown = cooldown
		return positive("the breaker cool-down", cooldown)
	})
}

// WithContexts sends contexts with the facts. A value that rules read belongs in the facts. LexQ
// stores the whole object with the execution, so keep personal data out of it. A/B routing reads
// its trafficKey from here: make it a surrogate key or a keyed hash, never an email address or a
// phone number. Send it as a string: LexQ routes a JSON number by the way it is written, so 109
// and 109.0 can get different versions. In the facts, trafficKey is ignored. With nil contexts,
// the call sends none.
func WithContexts(contexts map[string]any) CallOption {
	return callOption(func(s *callSettings) error {
		s.contexts = contexts
		return nil
	})
}

// WithIdempotencyKey sets the key that every attempt of the call sends. Without it, the client
// makes one for the call. A key is one or more printable ASCII characters with no space at either
// end. LexQ takes up to 255 of them, and answers a longer key with 400 (I-003). It stores the key
// with the execution, so keep personal data out of it, and hash an ID that is longer or not ASCII.
//
// A call that repeats a key has to be the same request: for 24 hours after a decision, LexQ answers
// 409 (I-001) when the group, the facts, or the contexts differ, even only in the order of a list
// or in how a number is written. Go ranges over a map in no fixed order, so sort a list that you
// make from one.
func WithIdempotencyKey(key string) CallOption {
	return callOption(func(s *callSettings) error {
		s.idempotencyKey = &key
		return nil
	})
}

func positive(what string, value time.Duration) error {
	if value <= 0 {
		return &invalidArgument{what + " must be more than 0"}
	}
	return nil
}

// goos is where the program runs, which the tests replace.
var goos = runtime.GOOS

// NewClient returns a client that sends the API key with every call. It fails with
// [ErrInvalidArgument] when the key or an option is out of range or an option is nil, and with
// [errors.ErrUnsupported] in a web page or a mobile app, where the key would reach every user,
// and in Node.js, which has the same GOOS as a web page. Keep the client out of a desktop app
// too, where the key would reach its user. It starts there, because it cannot tell such an app
// from a server.
func NewClient(apiKey string, options ...ClientOption) (*Client, error) {
	switch goos {
	case "js":
		return nil, fmt.Errorf("lexq: a client runs on a server only: a program built for GOOS=js can run in a web page, where the API key would reach every user: %w", errors.ErrUnsupported)
	case "android", "ios":
		return nil, fmt.Errorf("lexq: a client runs on a server only: in a mobile app, the API key would reach every user: %w", errors.ErrUnsupported)
	}
	if apiKey == "" || !printableASCII(apiKey) || strings.Contains(apiKey, " ") {
		return nil, &invalidArgument{"the API key must be a LexQ API key: printable ASCII with no spaces"}
	}
	s := clientSettings{
		limits:           limits{deadline: defaultDeadline, retries: true},
		baseURL:          defaultBaseURL,
		attemptTimeout:   defaultAttemptTimeout,
		breaker:          true,
		breakerThreshold: defaultBreakerThreshold,
		breakerCooldown:  defaultBreakerCooldown,
	}
	for _, option := range options {
		if option == nil {
			return nil, &invalidArgument{"an option is nil"}
		}
		if err := option.setClient(&s); err != nil {
			return nil, err
		}
	}
	baseURL, err := readBaseURL(s.baseURL)
	if err != nil {
		return nil, err
	}
	calls := &caller{baseURL: baseURL, sender: newSender(apiKey), attemptTimeout: s.attemptTimeout, limits: s.limits}
	if s.breaker {
		calls.breaker = &breaker{threshold: s.breakerThreshold, cooldown: s.breakerCooldown}
	}
	return &Client{calls: calls}, nil
}

// readBaseURL checks the base URL and returns it without a slash at its end. Its errors never
// quote the URL, which could hold a password.
func readBaseURL(text string) (string, error) {
	notAbsolute := &invalidArgument{"the base URL must be an absolute URL, such as " + defaultBaseURL}
	if !printableASCII(text) || strings.Contains(text, " ") {
		return "", notAbsolute
	}
	if strings.ContainsAny(text, "?#") {
		return "", &invalidArgument{"the base URL must not have a query or a fragment"}
	}
	base, err := url.Parse(text)
	if err != nil || base.Scheme == "" || base.Hostname() == "" {
		return "", notAbsolute
	}
	if base.User != nil {
		return "", &invalidArgument{"the base URL must not carry credentials. Give the API key to NewClient"}
	}
	host := strings.ToLower(base.Hostname())
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 {
			// No server has such a name, so every call would fail as if LexQ were down.
			return "", &invalidArgument{"the base URL must have an IP address or a valid DNS name as its host"}
		}
	}
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if base.Scheme != "https" && !(base.Scheme == "http" && loopback) {
		return "", &invalidArgument{"the base URL must use https. Plain http is accepted only for localhost, 127.0.0.1, and [::1]"}
	}
	if port := base.Port(); port != "" {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return "", &invalidArgument{"the base URL must have a port from 1 to 65535"}
		}
	}
	// A colon with no port after it means the port of the scheme.
	base.Host = strings.TrimSuffix(base.Host, ":")
	return strings.TrimRight(base.String(), "/"), nil
}

// groupURL returns the URL that runs a policy group, with the group ID as one path segment.
func groupURL(baseURL, groupID string) (*url.URL, error) {
	switch {
	case groupID == "":
		return nil, &invalidArgument{"the group ID is empty"}
	case groupID == "." || groupID == "..":
		return nil, &invalidArgument{`the group ID cannot be "` + groupID + `": in a URL it moves the request to another path`}
	case !utf8.ValidString(groupID):
		return nil, &invalidArgument{"the group ID is not valid UTF-8"}
	}
	// The base URL parsed once already, so this does too.
	return url.Parse(baseURL + "/api/v1/execution/groups/" + url.PathEscape(groupID))
}

// printableASCII reports whether every character of text is printable ASCII, a space included.
func printableASCII(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r > '~' })
}
