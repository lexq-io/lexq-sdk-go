package lexq

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// The most connections a client keeps open between calls, and how long each can go unused.
	maxUnused   = 64
	unusedLimit = 30 * time.Second
	// How much longer than its attempt a connection can take to open. A later attempt can use it.
	lateOpening = time.Second
	// How long the client looks for an answer once the request cannot go out. Any answer is there by
	// then, but a busy machine can take a while to get to it.
	lastLook = time.Second
	// How long the client waits for the rest of a request to go out once the answer is there, and for
	// a write of TLS on an unused connection. After that, it uses another connection. A container at
	// its CPU limit can stand still for 100 ms, and that alone should cost no connection.
	shortWait = 250 * time.Millisecond
	// The most bytes that the headers of one answer can have.
	maxHeaderBytes = 1 << 20
)

// connection is an open HTTP/1.1 connection to LexQ. It serves one attempt at a time. Over HTTP/2,
// many calls would share one, and once a network device dropped that connection, all of them would
// wait on it.
type connection struct {
	// session is what a request goes through: a TLS session, or tcp for plain http. Closing a TLS
	// session writes to it first, and while LexQ reads nothing, that write can wait. Closing tcp
	// ends every read and write at once.
	session, tcp net.Conn
	// answers reads at most limit.N more bytes from the session.
	answers *bufio.Reader
	limit   *io.LimitedReader

	// The rest is about a connection that no attempt is using. since is when the last attempt gave
	// it back, and keep how long it can stay unused.
	since time.Time
	keep  time.Duration
	// watched closes when the watch is over. quiet then says that the watch saw nothing arrive, not
	// even the end of the connection.
	watched chan struct{}
	quiet   bool
}

func newConnection(session, tcp net.Conn) *connection {
	limit := &io.LimitedReader{R: session, N: math.MaxInt64}
	return &connection{session: session, tcp: tcp, answers: bufio.NewReader(limit), limit: limit}
}

// exchange sends the request and reads the answer. LexQ can answer before it has the whole request,
// as when the body is too large, so the two go on at the same time. keep is how long the connection
// can then stay unused, or 0 when it cannot carry another request.
func (c *connection) exchange(request *http.Request) (got *answer, keep time.Duration, err error) {
	sent := make(chan error, 1)
	go func() {
		err := request.Write(c.session)
		if err != nil {
			// LexQ may have answered and closed the connection. That answer can still be read.
			c.tcp.SetReadDeadline(time.Now().Add(lastLook))
		}
		sent <- err
	}()
	got, keep, err = c.read()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// Only a request that could not go out sets a deadline.
		err = <-sent
	}
	if err != nil {
		return nil, 0, err
	}
	if keep > 0 {
		select {
		case unsent := <-sent:
			if unsent != nil {
				keep = 0
			}
		case <-time.After(shortWait):
			keep = 0
		}
	}
	return got, keep, nil
}

// read reads the answer.
func (c *connection) read() (got *answer, keep time.Duration, err error) {
	response, err := c.readHeaders()
	if err != nil {
		return nil, 0, err
	}
	got = &answer{status: response.StatusCode, retryAfter: response.Header.Get("Retry-After")}
	if response.ContentLength > maxResponseBytes {
		got.tooLarge = true
		return got, 0, nil
	}
	got.body, err = io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if len(got.body) > maxResponseBytes {
		got.body, got.tooLarge = nil, true
		return got, 0, nil
	}
	if !response.Close {
		keep = keepAlive(response.Header)
	}
	return got, keep, nil
}

// readHeaders reads an answer up to the end of its headers, after any interim ones.
func (c *connection) readHeaders() (*http.Response, error) {
	for {
		// The buffer can already hold some of them, which came with an interim answer.
		c.limit.N = maxHeaderBytes - int64(c.answers.Buffered())
		response, err := http.ReadResponse(c.answers, nil)
		if err != nil && c.limit.N == 0 {
			err = errHeaders
		}
		c.limit.N = math.MaxInt64
		if err == nil && response.StatusCode == http.StatusSwitchingProtocols {
			err = errSwitched
		}
		if err != nil || response.StatusCode < 100 || response.StatusCode >= 200 {
			return response, err
		}
	}
}

// keepAlive returns how long a connection can stay unused: 30 seconds, or half the time after which
// a Keep-Alive header says that LexQ closes it, when that is shorter. A request that goes out just
// as LexQ closes the connection is lost.
func keepAlive(headers http.Header) time.Duration {
	keep := unusedLimit
	for _, header := range headers.Values("Keep-Alive") {
		for parameter := range strings.SplitSeq(header, ",") {
			name, value, _ := strings.Cut(parameter, "=")
			seconds, err := strconv.ParseUint(strings.Trim(value, "\t \""), 10, 32)
			if err == nil && strings.EqualFold(strings.TrimSpace(name), "timeout") {
				keep = min(keep, time.Duration(seconds)*time.Second/2)
			}
		}
	}
	return keep
}

// keep holds a connection for a later attempt.
func (s *sender) keep(c *connection, limit time.Duration) {
	c.since, c.keep, c.watched = time.Now(), limit, make(chan struct{})
	// This ends a write too: TLS writes while it reads, as when LexQ asks for a new key.
	c.tcp.SetDeadline(c.since.Add(limit))
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.unused) == maxUnused {
		go c.session.Close()
		return
	}
	s.unused = append(s.unused, c)
	go s.watch(c)
}

// watch reads from an unused connection until an attempt takes it, its time is over, or something
// arrives: the end of the connection, or bytes that nobody asked for. When no attempt took it, the
// connection closes.
func (s *sender) watch(c *connection) {
	_, err := c.answers.Peek(1)
	c.quiet = errors.Is(err, os.ErrDeadlineExceeded)
	s.mu.Lock()
	i := slices.Index(s.unused, c)
	if i >= 0 {
		s.unused = slices.Delete(s.unused, i, i+1)
	}
	s.mu.Unlock()
	if i >= 0 {
		c.session.Close()
	}
	close(c.watched)
}

// take returns the unused connection that came back last, or nil when there is none that an attempt
// can trust.
func (s *sender) take() *connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.unused) > 0 {
		last := len(s.unused) - 1
		c := s.unused[last]
		s.unused = slices.Delete(s.unused, last, last+1)
		// The time of day goes on while the machine is suspended. The time that a deadline follows
		// can stop, and LexQ may have closed the connection meanwhile.
		unused := time.Now().Round(0).Sub(c.since.Round(0))
		if unused < c.keep && c.since.After(s.loss) {
			return c
		}
		c.tcp.Close()
	}
	return nil
}

// wake ends the watch over a connection, and reports whether the connection can carry a request: it
// is open, and no part of another answer arrived after the last one.
func (c *connection) wake() bool {
	// A write that TLS is making goes on, because cutting it off would break the TLS session.
	c.tcp.SetWriteDeadline(time.Time{})
	c.tcp.SetReadDeadline(time.Unix(1, 0))
	select {
	case <-c.watched:
	case <-time.After(shortWait):
		// LexQ takes nothing from this connection, so that write cannot end.
		return false
	}
	c.tcp.SetReadDeadline(time.Time{})
	// A watch that had only just begun may not have looked: a read whose deadline has passed returns
	// at once.
	return c.quiet && !inRecord(c.session) && !arrived(c.tcp)
}

// records is the connection under a TLS session. It follows the records that the session reads,
// because the session says nothing of a record before the whole of it is there.
type records struct {
	net.Conn
	// header holds what is there of the header of a record, and left counts the bytes behind the
	// header that are still to come.
	header []byte
	left   int
}

func (r *records) Read(b []byte) (int, error) {
	n, err := r.Conn.Read(b)
	for rest := b[:n]; len(rest) > 0; {
		if r.left > 0 {
			read := min(r.left, len(rest))
			r.left, rest = r.left-read, rest[read:]
			continue
		}
		r.header, rest = append(r.header, rest[0]), rest[1:]
		if len(r.header) == 5 {
			// The last two of its bytes hold the length of the rest of the record.
			r.left = int(r.header[3])<<8 | int(r.header[4])
			r.header = r.header[:0]
		}
	}
	return n, err
}

// inRecord reports whether a part of a TLS record is there, and the rest of it is not.
func inRecord(session net.Conn) bool {
	for {
		secured, ok := session.(*tls.Conn)
		if !ok {
			return false
		}
		under := secured.NetConn().(*records)
		if under.left > 0 || len(under.header) > 0 {
			return true
		}
		// The session with LexQ can run inside one with a proxy.
		session = under.Conn
	}
}

// open opens a connection for an attempt. When the attempt ends first, a later one can use the
// connection.
func (s *sender) open(ctx context.Context, target *url.URL) (*connection, error) {
	type result struct {
		connection *connection
		err        error
	}
	opened := make(chan result)
	go func() {
		// The dialer divides the time until this deadline among the addresses of the host.
		end, _ := ctx.Deadline()
		limit, stop := context.WithDeadline(context.Background(), end.Add(lateOpening))
		defer stop()
		// The attempt can end before its deadline.
		defer context.AfterFunc(ctx, func() { time.AfterFunc(lateOpening, stop) })()
		c, err := s.connect(limit, target)
		select {
		case opened <- result{c, err}:
		case <-ctx.Done():
			if err == nil {
				s.keep(c, unusedLimit)
			}
		}
	}()
	select {
	case r := <-opened:
		return r.connection, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// connect makes the TCP connection, opens a tunnel when the call goes through a proxy, and starts
// TLS.
func (s *sender) connect(ctx context.Context, target *url.URL) (*connection, error) {
	if target.Scheme == "http" {
		// The request stays on this machine. A proxy could read the API key in it.
		tcp, err := s.dial(ctx, "tcp", addressOf(target))
		if err != nil {
			return nil, err
		}
		return newConnection(tcp, tcp), nil
	}
	proxy, err := s.proxy(&http.Request{URL: target})
	if err != nil || proxy != nil && proxy.Scheme != "http" && proxy.Scheme != "https" {
		return nil, errProxyURL
	}
	first := target
	if proxy != nil {
		first = proxy
	}
	tcp, err := s.dial(ctx, "tcp", addressOf(first))
	if err != nil {
		if proxy != nil {
			err = proxyFailure{err}
		}
		return nil, err
	}
	defer context.AfterFunc(ctx, func() { tcp.Close() })()
	way := tcp
	if proxy != nil {
		way, err = s.tunnel(tcp, proxy, addressOf(target))
	}
	var session net.Conn
	if err == nil {
		session, err = s.secure(way, target.Hostname())
	}
	if err != nil {
		tcp.Close()
		return nil, err
	}
	return newConnection(session, tcp), nil
}

// tunnel asks a proxy for a tunnel to the address, and returns what the tunnel runs through: tcp,
// or a TLS session with a proxy that has an https URL.
func (s *sender) tunnel(tcp net.Conn, proxy *url.URL, address string) (net.Conn, error) {
	way := tcp
	if proxy.Scheme == "https" {
		session, err := s.secure(tcp, proxy.Hostname())
		if err != nil {
			return nil, proxyFailure{err}
		}
		way = session
	}
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: address},
		Host:   address,
		Header: http.Header{"User-Agent": {userAgent}},
	}
	if user := proxy.User; user != nil {
		password, _ := user.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
		request.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}
	if err := request.Write(way); err != nil {
		return nil, proxyFailure{err}
	}
	// LexQ says nothing before the TLS handshake, so this takes nothing that comes after the answer.
	response, err := newConnection(way, tcp).readHeaders()
	if err != nil {
		return nil, proxyFailure{err}
	}
	if response.StatusCode != http.StatusOK {
		return nil, namedFailure("the proxy answered " + strconv.Itoa(response.StatusCode))
	}
	return way, nil
}

// secure starts a TLS session with the host.
func (s *sender) secure(conn net.Conn, host string) (net.Conn, error) {
	config := s.tls.Clone()
	config.ServerName = host
	session := tls.Client(&records{Conn: conn}, config)
	if err := session.Handshake(); err != nil {
		return nil, err
	}
	return session, nil
}

// addressOf returns the host and the port of a URL.
func addressOf(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}
