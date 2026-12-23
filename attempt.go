package lexq

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sync"
	"time"
	"unicode"
)

const userAgent = "lexq-sdk-go/" + version

// sender makes the HTTP attempts of a client and keeps its connections.
type sender struct {
	// dial makes a TCP connection.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
	tls  *tls.Config
	// proxy returns the proxy of an https request, or nil when the request goes straight to LexQ.
	proxy func(*http.Request) (*url.URL, error)
	// authorize adds the API key to the headers of a request. The key lives in this function
	// alone, so nothing that prints a client can show it.
	authorize func(http.Header)

	mu sync.Mutex
	// unused holds the connections that no attempt is using. The last one came back last.
	unused []*connection
	// loss is the latest start of an attempt that lost a kept connection.
	loss time.Time
}

func newSender(apiKey string) *sender {
	return &sender{
		dial: new(net.Dialer).DialContext,
		// TLS 1.3 is used where both sides have it. The floor is 1.2, because the network of a
		// customer can inspect TLS with a device that has no 1.3.
		tls:       &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		proxy:     http.ProxyFromEnvironment,
		authorize: func(headers http.Header) { headers.Set("x-api-key", apiKey) },
	}
}

// answer is LexQ's answer to one attempt.
type answer struct {
	status     int
	retryAfter string
	body       []byte
	// tooLarge says that the body is larger than the client reads, so body is empty.
	tooLarge bool
}

// lost notes that an attempt on a kept connection got no whole answer. What broke the connection,
// such as a network device that dropped it, may have broken every connection that was unused when
// the attempt began. No later attempt uses such a connection, unless it has brought an answer
// since.
func (s *sender) lost(began time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if began.After(s.loss) {
		s.loss = began
	}
}

// link says which connection an attempt had.
type link struct {
	// open says that it had one, and kept that the connection was open before.
	open, kept bool
}

// send makes one attempt, which ends with ctx at the latest, and reads the whole answer. It
// returns an error when no whole answer arrived. A fresh attempt takes no connection that was open
// before.
func (s *sender) send(ctx context.Context, target *url.URL, idempotencyKey string, body []byte, fresh bool) (*answer, link, error) {
	request := &http.Request{
		Method: http.MethodPost,
		URL:    target,
		Header: http.Header{
			"Accept":          {"application/json"},
			"Content-Type":    {"application/json"},
			"Idempotency-Key": {idempotencyKey},
			"User-Agent":      {userAgent},
		},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
	s.authorize(request.Header)
	var used link
	for {
		if err := ctx.Err(); err != nil {
			return nil, used, err
		}
		var c *connection
		if !fresh {
			c = s.take()
		}
		used = link{open: true, kept: c != nil}
		if c == nil {
			var err error
			if c, err = s.open(ctx, target); err != nil {
				return nil, link{}, err
			}
		}
		release := context.AfterFunc(ctx, func() { c.tcp.Close() })
		if used.kept && !c.wake() {
			release()
			c.tcp.Close()
			// Checking each of the others this way could use up the time of the attempt.
			fresh = true
			continue
		}
		got, keep, err := c.exchange(request)
		if release() && keep > 0 {
			s.keep(c, keep)
		} else {
			c.tcp.Close()
		}
		return got, used, err
	}
}

// namedFailure is what kept an attempt from getting a whole answer, in the client's words.
type namedFailure string

func (f namedFailure) Error() string { return string(f) }

const (
	// The client asks for no other protocol.
	errSwitched namedFailure = "101 Switching Protocols"
	errHeaders  namedFailure = "the headers of the answer are larger than 1 MiB"
	errProxyURL namedFailure = "the proxy that HTTPS_PROXY names must have an http or https URL"
)

// proxyFailure is a failure of the connection to the proxy.
type proxyFailure struct{ error }

// failureName names what kept an attempt from getting a whole answer. It uses the text of an
// error only when the text is the client's own, the operating system's, or that of a TLS alert:
// another can quote LexQ's reply.
func failureName(err error) string {
	if named, ok := errors.AsType[namedFailure](err); ok {
		return named.Error()
	}
	if failed, ok := errors.AsType[proxyFailure](err); ok {
		return "the connection to the proxy failed: " + failureName(failed.error)
	}
	if system, ok := errors.AsType[*os.SyscallError](err); ok {
		return oneLine(system.Err.Error(), maxMessageLength)
	}
	if failed, ok := errors.AsType[*net.OpError](err); ok && (failed.Op == "remote error" || failed.Op == "local error") {
		// A TLS alert is a number, and crypto/tls has a text for each.
		return failed.Err.Error()
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		// When a host has several addresses, each gets only a part of the time.
		return "the connection did not open in time"
	}
	if lookup, ok := errors.AsType[*net.DNSError](err); ok {
		if lookup.IsNotFound {
			return "no such host"
		}
		return "the DNS lookup failed"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the connection closed before the whole answer arrived"
	}
	name := "the HTTP exchange failed"
	for ; err != nil; err = errors.Unwrap(err) {
		t := reflect.TypeOf(err)
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		// The innermost error with an exported type says the most, such as x509.HostnameError.
		if t.Name() != "" && unicode.IsUpper(rune(t.Name()[0])) {
			name = t.String()
		}
	}
	return name
}
