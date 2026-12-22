package lexq

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// No test calls LexQ. Most call a stand-in for it over a network in memory, in a bubble of
// testing/synctest. Time in a bubble passes only while every goroutine waits, so a test of the
// 15-second deadline measures exactly 15 seconds and takes none.

const testKey = "test-key-1"

// fakeLexQ answers the n-th request with its n-th responder, and every later one with the last.
type fakeLexQ struct {
	responders []http.HandlerFunc

	mu       sync.Mutex
	received []received
	// connections counts the connections the fake accepted, and closed those that ended.
	connections, closed int
}

type received struct {
	*http.Request
	body string
	at   time.Time
}

func (f *fakeLexQ) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.received = append(f.received, received{r, string(body), time.Now()})
	respond := f.responders[min(len(f.received), len(f.responders))-1]
	f.mu.Unlock()
	respond(w, r)
}

// requests returns the requests so far.
func (f *fakeLexQ) requests() []received {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.received
}

func (f *fakeLexQ) count(_ net.Conn, state http.ConnState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch state {
	case http.StateNew:
		f.connections++
	case http.StateClosed:
		f.closed++
	}
}

// connect returns a client of a fake LexQ on a network in memory, both of which end with the test.
func connect(t *testing.T, responders []http.HandlerFunc, options ...ClientOption) (*Client, *fakeLexQ) {
	t.Helper()
	fake := &fakeLexQ{responders: responders}
	server := &http.Server{Handler: fake, ConnState: fake.count}
	network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
	go server.Serve(network)
	t.Cleanup(func() {
		server.Close()
		// A bubble cannot end while a responder sleeps, so time passes here.
		time.Sleep(time.Minute)
	})
	return clientOf(t, network, options...), fake
}

// listen runs the script on each connection to a port of this machine, and returns the address.
func listen(t *testing.T, script func(conn net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				script(conn)
			}()
		}
	}()
	return listener.Addr().String()
}

// connectRaw returns a client whose every connection script answers: script gets the connection
// each time a whole request has arrived, and returns false to close it.
func connectRaw(t *testing.T, script func(conn net.Conn) bool, options ...ClientOption) *Client {
	t.Helper()
	network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
	t.Cleanup(func() { network.Close() })
	go func() {
		for {
			conn, err := network.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				requests := bufio.NewReader(conn)
				for {
					request, err := http.ReadRequest(requests)
					if err != nil {
						return
					}
					if _, err := io.Copy(io.Discard, request.Body); err != nil || !script(conn) {
						return
					}
				}
			}()
		}
	}()
	return clientOf(t, network, options...)
}

func clientOf(t *testing.T, network *memoryNetwork, options ...ClientOption) *Client {
	t.Helper()
	client := newClient(t, append([]ClientOption{WithBaseURL("http://localhost")}, options...)...)
	client.calls.sender.dial = network.dial
	return client
}

func newClient(t *testing.T, options ...ClientOption) *Client {
	t.Helper()
	client, err := NewClient(testKey, options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s := client.calls.sender
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, unused := range s.unused {
			unused.tcp.Close()
		}
	})
	return client
}

// memoryNetwork is a net.Listener for connections made with dial.
type memoryNetwork struct {
	dialed chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (n *memoryNetwork) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case n.dialed <- server:
		return client, nil
	case <-n.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (n *memoryNetwork) Accept() (net.Conn, error) {
	select {
	case conn := <-n.dialed:
		return conn, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}

func (n *memoryNetwork) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

func (n *memoryNetwork) Addr() net.Addr { return &net.IPAddr{} }

// execute makes a call whose fallback returns "fallback".
func execute(t *testing.T, client *Client, options ...CallOption) Result[string] {
	t.Helper()
	return executeWith(t, client, nil, options...)
}

func executeWith(t *testing.T, client *Client, facts map[string]any, options ...CallOption) Result[string] {
	t.Helper()
	result, err := Execute(t.Context(), client, "g", facts, func(*Error) (string, error) { return "fallback", nil }, options...)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// failure returns the error that sent the call to its fallback, or nil when it got a decision.
func failure(result Result[string]) *Error {
	failed, _ := errors.AsType[*Error](result.Err)
	return failed
}

// callOf returns a call whose attempts the test makes itself.
func callOf(t *testing.T, client *Client) *call {
	t.Helper()
	target, err := groupURL(client.calls.baseURL, "g")
	if err != nil {
		t.Fatal(err)
	}
	return &call{caller: client.calls, target: target, idempotencyKey: "k"}
}

// together makes the given number of calls at once, and returns when they have all ended.
func together(t *testing.T, client *Client, calls int, options ...CallOption) {
	t.Helper()
	var all sync.WaitGroup
	for range calls {
		all.Go(func() { execute(t, client, options...) })
	}
	all.Wait()
}

// answers returns the responders as a list.
func answers(responders ...http.HandlerFunc) []http.HandlerFunc { return responders }

// raw answers with the status, the headers, given as names and values in turn, and the body.
func raw(status int, body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		for i := 0; i < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

const aDecision = `{"result":"SUCCESS","data":{"traceId":"trace-1","executedAt":"2026-12-01T00:00:00Z","totalProcessingTimeMs":3}}`

// decides answers with a decision.
var decides = raw(200, aDecision)

// decisionText is a whole HTTP answer with a decision that has the trace ID, and with the headers,
// each of which ends its line.
func decisionText(traceID, headers string) string {
	body := strings.Replace(aDecision, "trace-1", traceID, 1)
	return fmt.Sprintf("HTTP/1.1 200 OK\r\n%sContent-Length: %d\r\n\r\n%s", headers, len(body), body)
}

// fails answers with an error of LexQ.
func fails(status int, code string, headers ...string) http.HandlerFunc {
	body, _ := json.Marshal(map[string]string{"result": "ERROR", "errorCode": code, "message": "Something went wrong."})
	return raw(status, string(body), headers...)
}

// hangs never answers.
func hangs(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// drops closes the connection without an answer.
func drops(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// after waits, then answers as respond does.
func after(wait time.Duration, respond http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(wait)
		respond(w, r)
	}
}
