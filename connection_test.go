package lexq

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCallsOneAfterAnotherShareAConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides, fails(400, "P-015"), raw(302, "", "Location", "/elsewhere"), fails(503, ""), decides))
		for range 4 {
			execute(t, client)
		}
		if len(fake.requests()) != 5 || fake.connections != 1 {
			t.Errorf("%d requests took %d connections, want 5 on 1", len(fake.requests()), fake.connections)
		}
	})
}

func TestARedirectIsNotFollowed(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(raw(status, "", "Location", "/elsewhere"), decides))
			if got, want := ended(execute(t, client)), fmt.Sprintf("response %d after 1 attempts", status); got != want || len(fake.requests()) != 1 {
				t.Errorf("the call ended with %s after %d requests, want %s after 1", got, len(fake.requests()), want)
			}
		})
	}
}

func TestAConnectionLeftUnusedIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides))
		execute(t, client)
		time.Sleep(30*time.Second - time.Nanosecond)
		execute(t, client)
		if fake.connections != 1 {
			t.Errorf("a connection unused for less than 30 seconds was not used again")
		}
		time.Sleep(30*time.Second + time.Nanosecond)
		synctest.Wait()
		if fake.closed != 1 || len(client.calls.sender.unused) != 0 {
			t.Errorf("a connection unused for 30 seconds is still open")
		}
		execute(t, client)
		if fake.connections != 2 {
			t.Errorf("a connection unused for 30 seconds was used again")
		}
	})
}

func TestAnUnusedConnectionClosesOverTLS(t *testing.T) {
	lexq := newSecureLexQ(t, decides)
	for _, test := range []struct {
		name string
		// ends waits for the end of the connection, and returns how LexQ sees it.
		ends func(conn net.Conn) error
		want error
	}{
		{"with a word to LexQ", func(conn net.Conn) error {
			_, err := conn.Read(make([]byte, 1))
			return err
		}, nil},
		{"though LexQ breaks the session and reads nothing", func(conn net.Conn) error {
			// Five zeros do not begin a TLS record. The client's side answers with an alert, which
			// waits for a reader.
			conn.Write(make([]byte, 5))
			_, err := conn.Write(make([]byte, 1))
			return err
		}, io.ErrClosedPipe},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
				client := clientOf(t, network, WithBaseURL("https://127.0.0.1"))
				client.calls.sender.tls.RootCAs = lexq.trusted()
				seen := make(chan error, 1)
				go func() {
					conn, _ := network.Accept()
					defer conn.Close()
					session := tls.Server(conn, lexq.TLS)
					http.ReadRequest(bufio.NewReader(session))
					io.WriteString(session, decisionText("t", ""))
					seen <- test.ends(conn)
				}()
				if result := execute(t, client); result.Err != nil {
					t.Fatal(result.Err)
				}
				select {
				case got := <-seen:
					if got != test.want {
						t.Errorf("the connection ended with %v, want %v", got, test.want)
					}
				case <-time.After(time.Minute):
					t.Error("the connection is still open after a minute")
				}
			})
		})
	}
}

func TestAnUnusedConnectionOnWhichTLSWaitsToWriteHoldsNoCall(t *testing.T) {
	lexq := newSecureLexQ(t, decides)
	for timeout, most := range map[time.Duration]time.Duration{
		10 * time.Second: 250 * time.Millisecond,
		// The attempt ends before it gives the connection up. The next one begins 50 to 100 ms later.
		40 * time.Millisecond: 140 * time.Millisecond,
	} {
		synctest.Test(t, func(t *testing.T) {
			network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
			t.Cleanup(func() { network.Close() })
			client := clientOf(t, network, WithBaseURL("https://127.0.0.1"), WithAttemptTimeout(timeout))
			client.calls.sender.tls.RootCAs = lexq.trusted()
			go func() {
				for opened := 1; ; opened++ {
					conn, err := network.Accept()
					if err != nil {
						return
					}
					session := tls.Server(conn, lexq.TLS)
					http.ReadRequest(bufio.NewReader(session))
					if opened > 3 {
						io.WriteString(session, decisionText("t", ""))
						continue
					}
					time.AfterFunc(time.Second, func() {
						io.WriteString(session, decisionText("t", ""))
						// Five zeros do not begin a TLS record. The client's side answers with an
						// alert, which waits for a reader.
						conn.Write(make([]byte, 5))
					})
				}
			}()
			together(t, client, 3, WithRetries(false))
			synctest.Wait()
			began := time.Now()
			result := execute(t, client)
			if took := time.Since(began); result.Err != nil || took > most {
				t.Errorf("with attempts of %v, the call ended with %s after %v, want a decision within %v", timeout, ended(result), took, most)
			}
		})
	}
}

func TestAConnectionIsKeptForHalfTheTimeThatLexQGives(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"timeout=10":                5 * time.Second,
		"max=5, Timeout = \"7\"":    3500 * time.Millisecond,
		"timeout=59":                29500 * time.Millisecond,
		"timeout=61":                30 * time.Second,
		"timeout=9999999999":        30 * time.Second,
		"timeout=-1, timeout=, max": 30 * time.Second,
		"timeout=20, timeout=8":     4 * time.Second,
		"max=5; timeout=6":          3 * time.Second,
		"timeout=0":                 0,
	} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(func(w http.ResponseWriter, r *http.Request) {
				// The semicolon stands between two headers.
				w.Header()["Keep-Alive"] = strings.Split(header, "; ")
				decides(w, r)
			}))
			execute(t, client)
			if want > 0 {
				time.Sleep(want - time.Nanosecond)
				execute(t, client)
			}
			if fake.connections != 1 {
				t.Errorf("after %q, a connection unused for less than %v was not used again", header, want)
			}
			time.Sleep(want)
			execute(t, client)
			if fake.connections != 2 {
				t.Errorf("after %q, a connection unused for %v was used again", header, want)
			}
		})
	}
}

func TestAConnectionThatOutlastedItsTimeUnseenIsNotUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides))
		execute(t, client)
		// As after the machine was suspended for 30 seconds, during which no deadline came closer.
		client.calls.sender.unused[0].since = time.Now().Round(0).Add(-30 * time.Second)
		execute(t, client)
		if fake.connections != 2 {
			t.Errorf("two calls took %d connections, want 2", fake.connections)
		}
	})
}

func TestAConnectionThatLexQClosesIsNotUsedAgain(t *testing.T) {
	for _, test := range []struct {
		name, answer string
		closes       bool
	}{
		{"without a word", decisionText("t", ""), true},
		{"after a word", decisionText("t", "Connection: close\r\n"), false},
		{"as HTTP/1.0 does", strings.Replace(decisionText("t", ""), "HTTP/1.1", "HTTP/1.0", 1), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				used := map[net.Conn]bool{}
				client := connectRaw(t, func(conn net.Conn) bool {
					mu.Lock()
					defer mu.Unlock()
					used[conn] = true
					io.WriteString(conn, test.answer)
					return !test.closes
				}, WithRetries(false))
				for range 2 {
					if got := ended(execute(t, client)); got != "decision" {
						t.Errorf("the call ended with %s", got)
					}
					synctest.Wait()
				}
				if len(used) != 2 {
					t.Errorf("two calls took %d connections, want 2", len(used))
				}
			})
		})
	}
}

func TestAnAnswerThatNobodyAskedForReachesNoCall(t *testing.T) {
	for name, later := range map[string]time.Duration{"right behind the answer": 0, "while no call uses the connection": time.Second} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var asked atomic.Int32
				client := connectRaw(t, func(conn net.Conn) bool {
					own := decisionText(fmt.Sprint(asked.Add(1)), "")
					if later == 0 {
						io.WriteString(conn, own+decisionText("unasked", ""))
						return true
					}
					io.WriteString(conn, own)
					time.Sleep(later)
					io.WriteString(conn, decisionText("unasked", ""))
					return true
				}, WithRetries(false))
				for call := range 3 {
					result := execute(t, client)
					if decision, ok := result.Decision(); !ok || decision.TraceID != fmt.Sprint(call+1) {
						t.Errorf("call %d got %v", call+1, result)
					}
					time.Sleep(2 * later)
				}
			})
		})
	}
}

// holding is a connection that keeps back what is written to it while holds is true.
type holding struct {
	net.Conn
	holds bool
	held  []byte
}

func (h *holding) Write(b []byte) (int, error) {
	if h.holds {
		h.held = append(h.held, b...)
		return len(b), nil
	}
	return h.Conn.Write(b)
}

func TestAPartOfAnAnswerThatNobodyAskedForReachesNoCall(t *testing.T) {
	lexq := newSecureLexQ(t, decides)
	proxies := map[string]func(*http.Request) (*url.URL, error){
		"straight to LexQ":         func(*http.Request) (*url.URL, error) { return nil, nil },
		"through a proxy over TLS": func(*http.Request) (*url.URL, error) { return url.Parse("https://127.0.0.1") },
	}
	for name, proxy := range proxies {
		// A part of the header of the TLS record, the whole header, and more.
		for _, part := range []int{1, 4, 5, 6, 100} {
			for _, later := range []time.Duration{0, time.Second} {
				t.Run(fmt.Sprintf("%s, %d bytes after %v", name, part, later), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
						t.Cleanup(func() { network.Close() })
						client := clientOf(t, network, WithBaseURL("https://127.0.0.1"), WithRetries(false))
						client.calls.sender.tls.RootCAs = lexq.trusted()
						client.calls.sender.proxy = proxy
						serve := func(conn net.Conn) {
							defer conn.Close()
							wire := &holding{Conn: conn}
							session := tls.Server(wire, lexq.TLS)
							if strings.Contains(name, "proxy") {
								http.ReadRequest(bufio.NewReader(session))
								io.WriteString(session, "HTTP/1.1 200 OK\r\n\r\n")
								session = tls.Server(session, lexq.TLS)
							}
							requests := bufio.NewReader(session)
							for {
								request, err := http.ReadRequest(requests)
								if err != nil {
									return
								}
								io.Copy(io.Discard, request.Body)
								conn.Write(wire.held)
								wire.held = nil
								io.WriteString(session, decisionText(request.Header.Get("Idempotency-Key"), ""))
								time.Sleep(later)
								wire.holds = true
								io.WriteString(session, decisionText("unasked", ""))
								wire.holds = false
								conn.Write(wire.held[:part])
								wire.held = wire.held[part:]
							}
						}
						go func() {
							for {
								conn, err := network.Accept()
								if err != nil {
									return
								}
								go serve(conn)
							}
						}()
						for _, key := range []string{"1", "2", "3"} {
							result := execute(t, client, WithIdempotencyKey(key))
							if decision, ok := result.Decision(); !ok || decision.TraceID != key {
								t.Errorf("call %s got %v", key, result)
							}
							time.Sleep(2 * time.Second)
						}
					})
				})
			}
		}
	}
}

// secureLexQ is a stand-in for LexQ over TLS, whose certificate names example.com.
type secureLexQ struct {
	*httptest.Server
	connections atomic.Int32
}

func newSecureLexQ(t *testing.T, responders ...http.HandlerFunc) *secureLexQ {
	t.Helper()
	lexq := &secureLexQ{Server: httptest.NewUnstartedServer(&fakeLexQ{responders: responders})}
	lexq.Config.ConnState = lexq.count
	lexq.EnableHTTP2 = true
	lexq.StartTLS()
	t.Cleanup(lexq.Close)
	return lexq
}

// count counts the connections that open.
func (s *secureLexQ) count(_ net.Conn, state http.ConnState) {
	if state == http.StateNew {
		s.connections.Add(1)
	}
}

// clientThrough returns a client that trusts the server and reaches it through the proxy.
func (s *secureLexQ) clientThrough(t *testing.T, proxy string, options ...ClientOption) *Client {
	t.Helper()
	client := newClient(t, append([]ClientOption{WithBaseURL("https://example.com")}, options...)...)
	client.calls.sender.tls.RootCAs = s.trusted()
	client.calls.sender.proxy = func(*http.Request) (*url.URL, error) { return url.Parse(proxy) }
	return client
}

func (s *secureLexQ) trusted() *x509.CertPool {
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	return roots
}

// tunnel is a proxy that leads every tunnel to the server.
func (s *secureLexQ) tunnel(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.com:443" || r.Header.Get("x-api-key") != "" {
			t.Errorf("the proxy got %s %s with the headers %v", r.Method, r.Host, r.Header)
		}
		onward, err := net.Dial("tcp", s.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer onward.Close()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		go func() {
			io.Copy(onward, conn)
			onward.Close()
		}()
		io.Copy(conn, onward)
	}
}

// waysToLexQ holds the ways a connection can open, each with a client that uses it.
var waysToLexQ = map[string]func(t *testing.T, lexq *secureLexQ) *Client{
	"over plain http": func(t *testing.T, lexq *secureLexQ) *Client {
		plain := httptest.NewUnstartedServer(lexq.Config.Handler)
		plain.Config.ConnState = lexq.count
		plain.Start()
		t.Cleanup(plain.Close)
		return newClient(t, WithBaseURL(plain.URL), WithRetries(false))
	},
	"straight to LexQ": func(t *testing.T, lexq *secureLexQ) *Client {
		client := newClient(t, WithBaseURL(lexq.URL), WithRetries(false))
		client.calls.sender.tls.RootCAs = lexq.trusted()
		return client
	},
	"through a proxy": func(t *testing.T, lexq *secureLexQ) *Client {
		proxy := httptest.NewServer(lexq.tunnel(t))
		t.Cleanup(proxy.Close)
		return lexq.clientThrough(t, proxy.URL, WithRetries(false))
	},
	"through a proxy over TLS": func(t *testing.T, lexq *secureLexQ) *Client {
		proxy := httptest.NewTLSServer(lexq.tunnel(t))
		t.Cleanup(proxy.Close)
		// Both servers of httptest have the same certificate.
		return lexq.clientThrough(t, proxy.URL, WithRetries(false))
	},
}

func TestAConnectionOutlivesTheAttemptThatOpenedIt(t *testing.T) {
	for name, open := range waysToLexQ {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lexq := newSecureLexQ(t, decides)
			client := open(t, lexq)
			for range 2 {
				if result := execute(t, client, WithDeadline(time.Second)); result.Err != nil {
					t.Fatal(result.Err)
				}
				// The time that the connection had to open is over by then.
				time.Sleep(2100 * time.Millisecond)
			}
			if got := lexq.connections.Load(); got != 1 {
				t.Errorf("two calls took %d connections, want 1", got)
			}
		})
	}
}

func TestAConnectionThatIsLateForItsAttemptServesALaterOne(t *testing.T) {
	for name, open := range waysToLexQ {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lexq := newSecureLexQ(t, decides)
			client := open(t, lexq)
			dial := client.calls.sender.dial
			client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				time.Sleep(600 * time.Millisecond)
				return dial(ctx, network, address)
			}
			// A new connection takes longer than such a call has.
			short := WithDeadline(500 * time.Millisecond)
			if got := ended(execute(t, client, short)); got != "deadline after 1 attempts" {
				t.Fatalf("the first call ended with %s", got)
			}
			// The time that the connection had to open is over by then.
			time.Sleep(1500 * time.Millisecond)
			if result := execute(t, client, short); result.Err != nil {
				t.Errorf("the second call did not use the late connection: %v", result.Err)
			}
			if got := lexq.connections.Load(); got != 1 {
				t.Errorf("two calls took %d connections, want 1", got)
			}
		})
	}
}

func TestARetryOpensItsConnectionTheSameWay(t *testing.T) {
	for name, open := range waysToLexQ {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lexq := newSecureLexQ(t, decides, drops, decides)
			client := open(t, lexq)
			execute(t, client)
			if result := execute(t, client, WithRetries(true)); result.Err != nil || lexq.connections.Load() != 2 {
				t.Fatalf("the call ended with %s, and it took %d connections in all, want a decision on 2", ended(result), lexq.connections.Load())
			}
			requests := lexq.Config.Handler.(*fakeLexQ).requests()
			first, retry := requests[1], requests[2]
			if first.Proto != "HTTP/1.1" || retry.Proto != first.Proto || !reflect.DeepEqual(retry.Header, first.Header) {
				t.Errorf("the first attempt sent %s with %v, and the retry %s with %v", first.Proto, first.Header, retry.Proto, retry.Header)
			}
		})
	}
}

func TestTheErrorSaysWhenTheProxyFailed(t *testing.T) {
	refuses := httptest.NewServer(raw(407, "secret"))
	defer refuses.Close()
	silent := httptest.NewServer(http.HandlerFunc(drops))
	defer silent.Close()
	unknown := httptest.NewUnstartedServer(nil)
	unknown.Config.ErrorLog = log.New(io.Discard, "", 0)
	unknown.StartTLS()
	defer unknown.Close()
	gone, refused := closedPort(t)
	patient := "http://" + listen(t, func(conn net.Conn) {
		http.ReadRequest(bufio.NewReader(conn))
		io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 403 Forbidden\r\n\r\n")
	})
	endless := "http://" + listen(t, func(conn net.Conn) {
		http.ReadRequest(bufio.NewReader(conn))
		_, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\n")
		for err == nil {
			_, err = io.WriteString(conn, "X: "+strings.Repeat("a", 1000)+"\r\n")
		}
	})
	for proxy, want := range map[string]string{
		endless:            "the connection to the proxy failed: the headers of the answer are larger than 1 MiB",
		refuses.URL:        "the proxy answered 407",
		patient:            "the proxy answered 403",
		silent.URL:         "the connection to the proxy failed: the connection closed before the whole answer arrived",
		unknown.URL:        "the connection to the proxy failed: x509.UnknownAuthorityError",
		"http://" + gone:   "the connection to the proxy failed: " + refused,
		"socks5://secret":  "the proxy that HTTPS_PROXY names must have an http or https URL",
		"http://secret:x/": "the proxy that HTTPS_PROXY names must have an http or https URL",
	} {
		client := newClient(t, WithBaseURL("https://example.com"), WithRetries(false))
		client.calls.sender.proxy = func(*http.Request) (*url.URL, error) { return url.Parse(proxy) }
		if got := failure(execute(t, client)); got.Reason != ReasonConnection || got.Error() != "could not reach LexQ: "+want {
			t.Errorf("got %s and %q, want %q", got.Reason, got, want)
		}
	}
}

func TestTheProxyGetsTheCredentialsInItsURL(t *testing.T) {
	asked := make(chan http.Header, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Header
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	client := newClient(t, WithBaseURL("https://example.com"), WithRetries(false))
	client.calls.sender.proxy = func(*http.Request) (*url.URL, error) {
		return url.Parse(strings.Replace(proxy.URL, "//", "//user:p%40ss@", 1))
	}
	execute(t, client)
	// "dXNlcjpwQHNz" is "user:p@ss" in Base64.
	if got, want := <-asked, (http.Header{"User-Agent": {userAgent}, "Proxy-Authorization": {"Basic dXNlcjpwQHNz"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("the proxy got the headers %v, want %v", got, want)
	}
}

func TestTheAddressOfAURL(t *testing.T) {
	for text, want := range map[string]string{
		"https://api.lexq.io":        "api.lexq.io:443",
		"http://localhost":           "localhost:80",
		"http://[::1]":               "[::1]:80",
		"https://[2001:db8::1]:8443": "[2001:db8::1]:8443",
	} {
		parsed, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := addressOf(parsed); got != want {
			t.Errorf("the address of %s is %s, want %s", text, got, want)
		}
	}
}

func TestPlainHTTPNeverUsesAProxy(t *testing.T) {
	lexq := httptest.NewServer(decides)
	defer lexq.Close()
	client := newClient(t, WithBaseURL(lexq.URL))
	client.calls.sender.proxy = func(request *http.Request) (*url.URL, error) {
		t.Errorf("the client asked for the proxy of %s", request.URL)
		return nil, nil
	}
	if result := execute(t, client); result.Err != nil {
		t.Error(result.Err)
	}
}

func TestTheProxyThatTheEnvironmentNames(t *testing.T) {
	const inner = "LEXQ_SDK_TEST_PROXY"
	if os.Getenv(inner) != "" {
		execute(t, newClient(t, WithBaseURL("https://lexq.invalid"), WithRetries(false)))
		return
	}
	asked := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Method + " " + r.Host
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	// A process reads the names of its proxies once, so another process makes the call. Of two names
	// that differ only in case, os/exec keeps the last on Windows.
	command := exec.Command(os.Args[0], "-test.run=^TestTheProxyThatTheEnvironmentNames$")
	command.Env = append(os.Environ(), inner+"=1", "https_proxy=", "no_proxy=", "NO_PROXY=", "HTTPS_PROXY="+proxy.URL)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	select {
	case got := <-asked:
		if want := "CONNECT lexq.invalid:443"; got != want {
			t.Errorf("the proxy got %s, want %s", got, want)
		}
	default:
		t.Error("the call did not go to the proxy")
	}
}

func TestAConnectionThatDoesNotOpenInTime(t *testing.T) {
	for _, test := range []struct {
		// addresses is how many the host has. The dialer gives each its share of the time.
		addresses     time.Duration
		option        CallOption
		want, message string
	}{
		{1, WithRetries(false), "deadline after 1 attempts", "LexQ did not answer within the 15000 ms deadline"},
		{1, WithDeadline(time.Minute), "timeout after 2 attempts", "LexQ did not answer within the 10000 ms attempt timeout"},
		// As when the first address does not answer, and the second refuses at once.
		{2, WithRetries(false), "connection after 1 attempts", "could not reach LexQ: the connection did not open in time"},
	} {
		synctest.Test(t, func(t *testing.T) {
			client := newClient(t, WithBaseURL("http://localhost"))
			client.calls.sender.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
				end, _ := ctx.Deadline()
				time.Sleep(time.Until(end) / test.addresses)
				return nil, &net.OpError{Op: "dial", Net: network, Err: os.ErrDeadlineExceeded}
			}
			if result := execute(t, client, test.option); ended(result) != test.want || result.Err.Error() != test.message {
				t.Errorf("the call ended with %s and %q, want %s and %q", ended(result), result.Err, test.want, test.message)
			}
			// A bubble cannot end while a connection is still opening.
			time.Sleep(time.Minute)
		})
	}
}

func TestAFailedAttemptClosesItsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(hangs, decides, decides, hangs, decides), WithAttemptTimeout(time.Second))
		for range 4 {
			if got := ended(execute(t, client)); got != "decision" {
				t.Fatal(got)
			}
		}
		// The first connection hangs as a new one, and the second after two answers. The calls after
		// a retry use the connection that it opened.
		if len(fake.requests()) != 6 || fake.connections != 3 {
			t.Errorf("%d requests took %d connections, want 6 on 3", len(fake.requests()), fake.connections)
		}
	})
}

// TestACallEndsWhileTLSWaitsToWrite has a server, or the proxy in front of it, break its TLS session
// and read nothing from then on. The client's side of that session answers with an alert, which
// waits for a reader. On a real network, such a write waits once the buffers between the two are
// full.
func TestACallEndsWhileTLSWaitsToWrite(t *testing.T) {
	lexq := newSecureLexQ(t, decides)
	const half = "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n{"
	for _, test := range []struct {
		name     string
		answer   string
		proxy    bool
		deadline time.Duration
		want     error
	}{
		{"at its deadline, before an answer", "", false, 500 * time.Millisecond, nil},
		{"at its deadline, in the middle of an answer", half, false, 500 * time.Millisecond, nil},
		{"at its deadline, through a proxy over TLS", "", true, 500 * time.Millisecond, nil},
		{"when it is canceled, before an answer", "", false, defaultDeadline, context.Canceled},
		{"when it is canceled, in the middle of an answer", half, false, defaultDeadline, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
			t.Cleanup(func() { network.Close() })
			broken := make(chan struct{})
			go func() {
				defer close(broken)
				conn, err := network.Accept()
				if err != nil {
					return
				}
				session := tls.Server(conn, lexq.TLS)
				if test.proxy {
					if _, err := http.ReadRequest(bufio.NewReader(session)); err != nil {
						return
					}
					io.WriteString(session, "HTTP/1.1 200 OK\r\n\r\n")
					session = tls.Server(session, lexq.TLS)
				}
				if _, err := http.ReadRequest(bufio.NewReader(session)); err != nil {
					return
				}
				io.WriteString(session, test.answer)
				// Five zeros do not begin a TLS record.
				conn.Write(make([]byte, 5))
			}()
			client := clientOf(t, network, WithBaseURL("https://127.0.0.1"), WithDeadline(test.deadline))
			client.calls.sender.tls.RootCAs = lexq.trusted()
			client.calls.sender.proxy = func(*http.Request) (*url.URL, error) {
				if test.proxy {
					return url.Parse("https://127.0.0.1")
				}
				return nil, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			returned := make(chan error, 1)
			go func() {
				_, err := Execute(ctx, client, "g", nil, func(*Error) (string, error) { return "", nil })
				returned <- err
			}()
			<-broken
			if test.want != nil {
				cancel()
			}
			select {
			case err := <-returned:
				if err != test.want {
					t.Errorf("the call returned %v, want %v", err, test.want)
				}
			case <-time.After(3 * time.Second):
				t.Error("the call has not returned")
			}
		})
	}
}

func TestARequestThatAKeptConnectionLosesIsAnAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides, drops, decides), WithRetries(false))
		execute(t, client)
		if got := ended(execute(t, client)); got != "connection after 1 attempts" || len(fake.requests()) != 2 {
			t.Errorf("the call ended with %s after %d requests in all, want a lost connection after 2", got, len(fake.requests()))
		}
	})
}

// failingWrites is a connection whose every write fails, after its bytes went out or before. A read
// takes as long as late says to begin, as on a machine without time for it.
type failingWrites struct {
	net.Conn
	goOut bool
	late  time.Duration
}

func (f failingWrites) Read(b []byte) (int, error) {
	time.Sleep(f.late)
	return f.Conn.Read(b)
}

func (f failingWrites) Write(b []byte) (int, error) {
	if f.goOut {
		f.Conn.Write(b)
	}
	return 0, &net.OpError{Op: "write", Err: errors.New("no buffer space")}
}

func TestARequestThatCannotGoOut(t *testing.T) {
	for _, test := range []struct {
		goesOut    bool
		late, took time.Duration
		want       string
	}{
		{false, 0, time.Second, "could not reach LexQ: net.OpError"},
		// LexQ can answer without the rest of the request.
		{true, 0, 0, ""},
		{true, 900 * time.Millisecond, 900 * time.Millisecond, ""},
	} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(decides), WithRetries(false))
			reach := client.calls.sender.dial
			client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := reach(ctx, network, address)
				return failingWrites{conn, test.goesOut, test.late}, err
			}
			for range 2 {
				began := time.Now()
				got := ""
				if result := execute(t, client); result.Err != nil {
					got = result.Err.Error()
				}
				if took := time.Since(began); got != test.want || took != test.took {
					t.Errorf("%+v: the call ended with %q after %v", test, got, took)
				}
			}
			synctest.Wait()
			if fake.connections != 2 {
				t.Errorf("two calls took %d connections, want 2", fake.connections)
			}
		})
	}
}

// slowWrites is a connection that takes a second for each write.
type slowWrites struct{ net.Conn }

func (s slowWrites) Write(b []byte) (int, error) {
	time.Sleep(time.Second)
	return s.Conn.Write(b)
}

func TestTheLimitOfAnUnusedConnectionEndsWhenAnAttemptTakesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides), WithRetries(false))
		reach := client.calls.sender.dial
		client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := reach(ctx, network, address)
			return slowWrites{conn}, err
		}
		execute(t, client)
		time.Sleep(29500 * time.Millisecond)
		if result := execute(t, client); result.Err != nil || fake.connections != 1 {
			t.Errorf("the second call ended with %s, and the two took %d connections, want a decision on 1", ended(result), fake.connections)
		}
	})
}

// rekeying is a session that writes before it reads, as TLS does when LexQ asks for a new key.
type rekeying struct{ net.Conn }

func (r rekeying) Read(b []byte) (int, error) {
	if _, err := r.Conn.Write([]byte("k")); err != nil {
		return 0, err
	}
	return r.Conn.Read(b)
}

func TestAnAttemptLetsTLSFinishAWrite(t *testing.T) {
	// A TLS session in which a write failed can carry no other request.
	for _, unused := range []time.Duration{0, unusedLimit - time.Millisecond} {
		synctest.Test(t, func(t *testing.T) {
			near, far := net.Pipe()
			wrote := make(chan bool)
			go func() {
				time.Sleep(unused + 10*time.Millisecond)
				_, err := far.Read(make([]byte, 1))
				wrote <- err == nil
			}()
			s := &sender{}
			s.keep(newConnection(rekeying{near}, near), unusedLimit)
			time.Sleep(unused)
			synctest.Wait()
			usable := s.take().wake()
			near.Close()
			if wentOut := <-wrote; !usable || !wentOut {
				t.Errorf("after %v, the connection can carry a request: %v, and its write went out: %v, want true for both", unused, usable, wentOut)
			}
		})
	}
}

func TestAConnectionThatNoAttemptWillUseCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := after(time.Second, decides)
		client, fake := connect(t, answers(slow, slow, drops, decides), WithRetries(false))
		together(t, client, 2)
		execute(t, client)
		// The connection that is left was open when the lost attempt began.
		execute(t, client)
		synctest.Wait()
		if fake.connections != 3 || fake.closed != 2 {
			t.Errorf("of %d connections, %d are closed, want 2 of 3", fake.connections, fake.closed)
		}
	})
}

func TestAfterAKeptConnectionFailsNoAttemptTakesTheOthers(t *testing.T) {
	const half = "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{"
	const switches = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n"
	// As when a network device drops the connections it tracks, closing them or staying silent,
	// before an answer or in the middle of one.
	for _, test := range []struct {
		name, lastWords string
		closes          bool
	}{
		{"silent before an answer", "", false},
		{"silent inside an answer", half, false},
		{"closed before an answer", "", true},
		{"closed inside an answer", half, true},
		{"switched to another protocol", switches, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				known, dropped := map[net.Conn]bool{}, map[net.Conn]bool{}
				asked := 0
				client := connectRaw(t, func(conn net.Conn) bool {
					mu.Lock()
					lost := dropped[conn]
					if lost {
						asked++
					}
					known[conn] = true
					mu.Unlock()
					if lost {
						io.WriteString(conn, test.lastWords)
						return !test.closes
					}
					time.Sleep(time.Second)
					fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(aDecision), aDecision)
					return true
				})
				together(t, client, 5)
				mu.Lock()
				dropped = maps.Clone(known)
				mu.Unlock()
				if result := execute(t, client); result.Err != nil {
					t.Errorf("the retry took a lost connection: %v", result.Err)
				}
				// One of these takes the connection that the retry opened.
				together(t, client, 2, WithRetries(false))
				if asked != 1 || len(known) != 7 {
					t.Errorf("%d requests went out on lost connections, and %d connections opened, want 1 and 7", asked, len(known))
				}
			})
		})
	}
}

func TestAfterAConnectionFailsNoAttemptOfTheCallTakesAnother(t *testing.T) {
	// One of two calls gets its answer. As far as the client can tell, a network device may have
	// dropped both connections right after it. The 503 comes over a third one, so it says nothing
	// about them.
	slow := after(time.Second, decides)
	for _, test := range []struct {
		name string
		// kept is how many connections are open before the two calls.
		kept, requests, connections int
		responders                  []http.HandlerFunc
	}{
		{"new connections", 0, 4, 4, answers(hangs, slow, fails(503, ""), decides)},
		{"kept connections", 2, 6, 4, answers(slow, slow, hangs, slow, fails(503, ""), decides)},
		{"another protocol", 0, 3, 3, answers(after(20*time.Millisecond, raw(101, "")), after(10*time.Millisecond, decides), decides)},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fake := connect(t, test.responders)
				together(t, client, test.kept)
				together(t, client, 2)
				if len(fake.requests()) != test.requests || fake.connections != test.connections {
					t.Errorf("%d requests took %d connections, want %d on %d", len(fake.requests()), fake.connections, test.requests, test.connections)
				}
			})
		})
	}
}

func TestAfterA502OrA504TheNextAttemptOpensAConnection(t *testing.T) {
	for _, test := range []struct {
		name        string
		responders  []http.HandlerFunc
		connections int
	}{
		{"502", answers(fails(502, ""), decides), 2},
		{"504", answers(fails(504, ""), decides), 2},
		{"503", answers(fails(503, ""), decides), 1},
		{"502 with I-002", answers(fails(502, "I-002"), decides), 1},
		{"503 and then 502", answers(fails(503, ""), fails(502, ""), decides), 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fake := connect(t, test.responders)
				execute(t, client)
				if len(fake.requests()) != len(test.responders) || fake.connections != test.connections {
					t.Errorf("%d requests took %d connections, want %d on %d", len(fake.requests()), fake.connections, len(test.responders), test.connections)
				}
			})
		})
	}
}

func TestA502LeavesTheKeptConnectionsInUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := after(time.Second, decides)
		client, fake := connect(t, answers(slow, slow, fails(502, ""), decides, slow))
		together(t, client, 2)
		execute(t, client)
		// The retry after the 502 opened the third connection.
		together(t, client, 2)
		if len(fake.requests()) != 6 || fake.connections != 3 {
			t.Errorf("%d requests took %d connections, want 6 on 3", len(fake.requests()), fake.connections)
		}
	})
}

func TestAnAttemptWithoutAConnectionLeavesTheOthersAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(after(time.Second, decides)))
		together(t, client, 2)
		hasty := callOf(t, client)
		if _, timedOut, _ := hasty.attempt(t.Context(), 0); !timedOut || hasty.opened {
			t.Fatalf("an attempt without any time timed out: %v, and it had a connection: %v, want true and false", timedOut, hasty.opened)
		}
		together(t, client, 2)
		if len(fake.requests()) != 4 || fake.connections != 2 {
			t.Errorf("%d requests took %d connections, want 4 on 2", len(fake.requests()), fake.connections)
		}
	})
}

func TestAnAttemptThatFindsOnlyLostConnectionsAndOpensNoneHadNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := after(time.Second, decides)
		client, fake := connect(t, answers(slow, slow, drops), WithRetries(false))
		together(t, client, 2)
		// From here on, no attempt uses the connection that is left.
		execute(t, client)
		client.calls.sender.dial = func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.DNSError{IsTimeout: true}
		}
		made := callOf(t, client)
		// As after an earlier attempt that had a connection.
		made.opened = true
		if _, _, err := made.attempt(t.Context(), time.Second); err == nil || made.opened || len(fake.requests()) != 3 {
			t.Errorf("the attempt ended with %v after %d requests in all, and it had a connection: %v, want no address, 3, and false", err, len(fake.requests()), made.opened)
		}
	})
}

func TestAnAttemptWhoseHandshakeFailsHadNoConnection(t *testing.T) {
	for _, silent := range []bool{false, true} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			if silent {
				io.Copy(io.Discard, conn)
			}
		}()
		made := callOf(t, newClient(t, WithBaseURL("https://"+listener.Addr().String())))
		if _, timedOut, err := made.attempt(t.Context(), time.Second); err == nil || timedOut != silent || made.opened {
			t.Errorf("with a silent server: %v, the attempt ended with %v, and it had a connection: %v, want false", silent, err, made.opened)
		}
	}
}

func TestWhileOtherCallsGetAnswersTheRetryTakesNoLostConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		unused, lost := map[net.Conn]bool{}, map[net.Conn]bool{}
		opened, unanswered := 0, 0
		client := connectRaw(t, func(conn net.Conn) bool {
			mu.Lock()
			silent := lost[conn]
			if silent {
				unanswered++
			} else if !unused[conn] {
				opened++
			}
			delete(unused, conn)
			mu.Unlock()
			if silent {
				return true
			}
			time.Sleep(time.Second)
			mu.Lock()
			unused[conn] = true
			mu.Unlock()
			fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(aDecision), aDecision)
			return true
		})
		together(t, client, 3)
		var steady sync.WaitGroup
		steady.Go(func() {
			for range 15 {
				if result := execute(t, client); result.Err != nil {
					t.Errorf("a call on a connection that works failed: %v", result.Err)
				}
			}
		})
		time.Sleep(500 * time.Millisecond)
		mu.Lock()
		// As when a network device drops the connections that no call is using.
		lost, unused = unused, map[net.Conn]bool{}
		mu.Unlock()
		if result := execute(t, client); result.Err != nil {
			t.Errorf("the retry took the other lost connection: %v", result.Err)
		}
		steady.Wait()
		if opened != 4 || unanswered != 1 {
			t.Errorf("%d connections opened, and %d requests went out on lost ones, want 4 and 1", opened, unanswered)
		}
	})
}

func TestTheLatestStartOfALostAttemptCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := after(time.Second, decides)
		client, fake := connect(t, answers(slow, slow, slow, hangs, slow, slow, hangs, decides), WithRetries(false))
		together(t, client, 3)
		// This attempt begins before the other one that is lost, and ends after it.
		var first sync.WaitGroup
		first.Go(func() { execute(t, client, WithDeadline(10*time.Second)) })
		time.Sleep(time.Second)
		together(t, client, 2)
		time.Sleep(time.Second)
		execute(t, client, WithDeadline(time.Second))
		first.Wait()
		// The connection that is left brought an answer between the two starts.
		execute(t, client)
		if len(fake.requests()) != 8 || fake.connections != 4 {
			t.Errorf("%d requests took %d connections, want 8 on 4", len(fake.requests()), fake.connections)
		}
	})
}

func TestAConnectionInUseWhenAnotherIsLostStaysOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := after(time.Second, decides)
		client, fake := connect(t, answers(slow, slow, after(100*time.Millisecond, drops), slow, decides), WithRetries(false))
		together(t, client, 2)
		together(t, client, 2)
		execute(t, client)
		if len(fake.requests()) != 5 || fake.connections != 2 {
			t.Errorf("%d requests took %d connections, want 5 on 2", len(fake.requests()), fake.connections)
		}
	})
}

func TestAfterALateConnectionFailsTheRetryTakesANewOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(decides))
		reach := client.calls.sender.dial
		var dialed atomic.Int32
		client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			time.Sleep(time.Second)
			if dialed.Add(1) > 2 {
				return reach(ctx, network, address)
			}
			// As when a network device drops a connection without closing it.
			near, far := net.Pipe()
			go io.Copy(io.Discard, far)
			return near, nil
		}
		// Both connections open after the calls that they were for.
		together(t, client, 2, WithDeadline(500*time.Millisecond))
		time.Sleep(time.Second)
		if result := execute(t, client); result.Err != nil {
			t.Errorf("the retry took the other connection that does not answer: %v", result.Err)
		}
	})
}

func TestAnAttemptThatFailsWhileOthersGetAnswersClosesOnlyItsOwnConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		second := after(time.Second, decides)
		client, fake := connect(t, answers(second, second, second, hangs, second), WithRetries(false))
		for range 3 {
			together(t, client, 3, WithDeadline(5*time.Second))
		}
		if len(fake.requests()) != 9 || fake.connections != 4 {
			t.Errorf("%d requests took %d connections, want 9 on 4", len(fake.requests()), fake.connections)
		}
	})
}

func TestAFailureOnANewConnectionLeavesTheKeptOnesOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := after(time.Second, decides)
		client, fake := connect(t, answers(slow, slow, hangs, slow, drops, decides))
		together(t, client, 2)
		// One of these calls loses a kept connection, and its retry loses a new one.
		together(t, client, 2)
		execute(t, client)
		if len(fake.requests()) != 6 || fake.connections != 3 {
			t.Errorf("%d requests took %d connections, want 6 on 3", len(fake.requests()), fake.connections)
		}
	})
}

func TestWhenNoConnectionOpensTheRetryTakesAKeptOne(t *testing.T) {
	// As when a name server is down. The attempt ends when it finds that out, or before, by its
	// timeout.
	for finds, ends := range map[time.Duration]time.Duration{2 * time.Second: 2 * time.Second, time.Minute: 10 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			// The first call gives its connection back while the second waits to try again.
			client, fake := connect(t, answers(after(ends+20*time.Millisecond, decides), decides))
			reach := client.calls.sender.dial
			var dialed atomic.Int32
			client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				if dialed.Add(1) == 1 {
					return reach(ctx, network, address)
				}
				time.Sleep(finds)
				return nil, &net.DNSError{IsTimeout: true}
			}
			var first sync.WaitGroup
			first.Go(func() { execute(t, client, WithRetries(false)) })
			time.Sleep(time.Millisecond)
			if result := execute(t, client); result.Err != nil || len(fake.requests()) != 2 {
				t.Errorf("without an address for %v, the call ended with %s after %d requests in all, want a decision after 2", finds, ended(result), len(fake.requests()))
			}
			first.Wait()
		})
	}
}

// punctual is a context whose error follows the clock. That of the context package waits for a
// timer, and the timer of an attempt that ends at the same instant can run first.
type punctual struct{ context.Context }

func (p punctual) Err() error {
	if end, _ := p.Deadline(); !time.Now().Before(end) {
		return context.DeadlineExceeded
	}
	return p.Context.Err()
}

func TestAPassedDeadlineCountsAsALostConnectionAndACancellationDoesNot(t *testing.T) {
	for _, test := range []struct {
		canceled    bool
		want        error
		connections int
	}{
		{true, context.Canceled, 2},
		// A context whose deadline passes does not cancel the call: LexQ did not answer in time.
		{false, nil, 3},
	} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(after(time.Second, decides), after(time.Second, decides), hangs, decides))
			together(t, client, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if test.canceled {
				time.AfterFunc(time.Second, cancel)
			}
			if _, err := Execute(punctual{ctx}, client, "g", nil, func(*Error) (string, error) { return "", nil }); err != test.want {
				t.Fatalf("the call returned %v, want %v", err, test.want)
			}
			execute(t, client)
			if len(fake.requests()) != 4 || fake.connections != test.connections {
				t.Errorf("after a canceled call: %v, %d requests took %d connections, want 4 on %d", test.canceled, len(fake.requests()), fake.connections, test.connections)
			}
		})
	}
}

func TestAnAnswerBeforeTheWholeRequestCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
		t.Cleanup(func() { network.Close() })
		go func() {
			conn, err := network.Accept()
			if err != nil {
				return
			}
			io.ReadFull(conn, make([]byte, 1000))
			body := `{"result":"ERROR","errorCode":"C-011","message":"Request body too large."}`
			fmt.Fprintf(conn, "HTTP/1.1 413 Payload Too Large\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			// Nothing reads the rest of that request, so the next call needs another connection.
			if conn, err = network.Accept(); err == nil {
				http.ReadRequest(bufio.NewReader(conn))
				io.WriteString(conn, decisionText("t", ""))
			}
		}()
		client := clientOf(t, network, WithRetries(false))
		began := time.Now()
		result := executeWith(t, client, map[string]any{"pad": strings.Repeat("x", 1<<20)})
		if got, took := ended(result), time.Since(began); got != "response 413 C-011 after 1 attempts" || took != 250*time.Millisecond {
			t.Errorf("the call ended with %s after %v, want the 413 after 250ms", got, took)
		}
		if got := ended(execute(t, client)); got != "decision" {
			t.Errorf("the next call ended with %s", got)
		}
	})
}

func TestAnAnswerFromAServerThatClosesBeforeTheWholeRequestCounts(t *testing.T) {
	// What the server left unread resets the connection, and the request stops going out. The answer
	// arrived before that. By RFC 9112, section 9.6, a system can drop what it holds of an answer
	// when the connection is reset.
	body := `{"result":"ERROR","errorCode":"C-011","message":"Request body too large."}`
	// Only the certificate of this server is used.
	lexq := newSecureLexQ(t, decides)
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			client := newClient(t, WithRetries(false), WithBreaker(false), WithBaseURL(scheme+"://"+listen(t, func(conn net.Conn) {
				if scheme == "https" {
					conn = tls.Server(conn, lexq.TLS)
				}
				http.ReadRequest(bufio.NewReader(conn))
				fmt.Fprintf(conn, "HTTP/1.1 413 Payload Too Large\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			})))
			client.calls.sender.tls.RootCAs = lexq.trusted()
			for range 20 {
				got := ended(executeWith(t, client, map[string]any{"pad": strings.Repeat("x", 4<<20)}))
				if runtime.GOOS == "windows" && got == "connection after 1 attempts" {
					t.Skip("Windows dropped an answer")
				}
				if got != "response 413 C-011 after 1 attempts" {
					t.Errorf("the call ended with %s", got)
				}
			}
		})
	}
}

func TestTheDeadlineCoversARequestThatGoesOutSlowly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &memoryNetwork{dialed: make(chan net.Conn), closed: make(chan struct{})}
		t.Cleanup(func() { network.Close() })
		go func() {
			conn, err := network.Accept()
			for err == nil {
				_, err = io.ReadFull(conn, make([]byte, 1000))
				time.Sleep(100 * time.Millisecond)
			}
		}()
		began := time.Now()
		result := executeWith(t, clientOf(t, network), map[string]any{"pad": strings.Repeat("x", 64000)}, WithRetries(false), WithDeadline(time.Second))
		if took := time.Since(began); ended(result) != "deadline after 1 attempts" || took != time.Second {
			t.Errorf("the call ended with %s after %v, want its deadline after 1s", ended(result), took)
		}
		// LexQ notices that the connection closed.
		time.Sleep(time.Second)
	})
}

func TestTheClientKeepsAtMost64UnusedConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(after(time.Second, decides)))
		together(t, client, 70)
		synctest.Wait()
		if fake.closed != 6 {
			t.Errorf("after 70 calls at once, %d connections are closed, want 6", fake.closed)
		}
		together(t, client, 70)
		if fake.connections != 70+6 {
			t.Errorf("140 calls, 70 at a time, took %d connections, want 76", fake.connections)
		}
	})
}

func TestConcurrentCallsEachGetTheirOwnAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		facts := strings.TrimSuffix(strings.TrimPrefix(string(body), `{"facts":`), "}")
		raw(200, `{"result":"SUCCESS","data":{"traceId":"t","executedAt":"now","totalProcessingTimeMs":1,"inputFacts":`+facts+`}}`)(w, r)
	}))
	defer server.Close()
	client := newClient(t, WithBaseURL(server.URL))
	var all sync.WaitGroup
	for worker := range 8 {
		all.Go(func() {
			for call := range 20 {
				sent := fmt.Sprintf("%d-%d", worker, call)
				result := executeWith(t, client, map[string]any{"sent": sent})
				if decision, ok := result.Decision(); !ok || decision.InputFacts["sent"] != sent {
					t.Errorf("a call that sent %s got %v", sent, result)
				}
			}
		})
	}
	all.Wait()
}

func TestHTTPS(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 || r.TLS.NegotiatedProtocol != "http/1.1" {
			t.Errorf("the client agreed on %q and sent the request over %s", r.TLS.NegotiatedProtocol, r.Proto)
		}
		decides(w, r)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	// The server logs each handshake that the client gives up on.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	trusted := x509.NewCertPool()
	trusted.AddCert(server.Certificate())

	for _, test := range []struct {
		name, host string
		roots      *x509.CertPool
		want       string
	}{
		{"a trusted certificate for the host", "127.0.0.1", trusted, ""},
		{"a certificate that nobody vouches for", "127.0.0.1", x509.NewCertPool(), "could not reach LexQ: x509.UnknownAuthorityError"},
		{"a certificate for another host", "localhost", trusted, "could not reach LexQ: x509.HostnameError"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newClient(t, WithBaseURL("https://"+net.JoinHostPort(test.host, port)), WithRetries(false))
			client.calls.sender.tls.RootCAs = test.roots
			result := execute(t, client)
			got := ""
			if result.Err != nil {
				got = result.Err.Error()
			}
			if got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestAServerWithoutTLS12IsRefused(t *testing.T) {
	server := httptest.NewUnstartedServer(decides)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS11, MaxVersion: tls.VersionTLS11}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	client := newClient(t, WithBaseURL(server.URL), WithRetries(false))
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client.calls.sender.tls.RootCAs = roots
	if got, want := execute(t, client).Err.Error(), "could not reach LexQ: tls: protocol version not supported"; got != want {
		t.Errorf("a call to a server that has only TLS 1.1 ended with %q, want %q", got, want)
	}
}

// closedPort returns an address where nothing listens, and what the system says to a connection
// there.
func closedPort(t *testing.T) (address, refused string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	address = listener.Addr().String()
	_, err = net.Dial("tcp", address)
	system, ok := errors.AsType[*os.SyscallError](err)
	if !ok {
		t.Fatalf("a connection to a closed port gave %v", err)
	}
	return address, system.Err.Error()
}

func TestAConnectionThatCannotOpen(t *testing.T) {
	address, refused := closedPort(t)
	if got := ended(execute(t, newClient(t, WithBaseURL("http://"+address)))); got != "connection after 2 attempts" {
		t.Errorf("a port where nothing listens ended with %s", got)
	}
	if got, want := execute(t, newClient(t, WithBaseURL("http://"+address), WithRetries(false))).Err.Error(), "could not reach LexQ: "+refused; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// RFC 6761 keeps the .invalid domain from ever naming a host.
	result := execute(t, newClient(t, WithBaseURL("https://lexq.invalid"), WithRetries(false)))
	if got := result.Err.Error(); got != "could not reach LexQ: no such host" && got != "could not reach LexQ: the DNS lookup failed" {
		t.Errorf("got %q", got)
	}
}

func TestTheNamesOfFailures(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("read: %w", io.ErrUnexpectedEOF), "the connection closed before the whole answer arrived"},
		{errors.New("malformed HTTP response \"secret\""), "the HTTP exchange failed"},
		{&net.OpError{Op: "local error", Err: tls.AlertError(20)}, "tls: bad record MAC"},
	} {
		if got := failureName(test.err); got != test.want {
			t.Errorf("%q is named %q, want %q", test.err, got, test.want)
		}
	}
}

func TestAConnectionHasOneMoreSecondToOpenAfterItsAttempt(t *testing.T) {
	for _, test := range []struct {
		canceled bool
		// late is how long after the attempt the connection opens.
		late   time.Duration
		dialed int32
	}{
		{false, time.Second - time.Nanosecond, 1},
		{false, time.Second + time.Nanosecond, 2},
		{true, time.Second - time.Nanosecond, 1},
		{true, time.Second + time.Nanosecond, 2},
	} {
		synctest.Test(t, func(t *testing.T) {
			client, _ := connect(t, answers(decides))
			reach := client.calls.sender.dial
			var dialed atomic.Int32
			client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				if dialed.Add(1) == 1 {
					select {
					case <-time.After(5*time.Second + test.late):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return reach(ctx, network, address)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			made, limit := callOf(t, client), 5*time.Second
			if test.canceled {
				limit = time.Minute
				time.AfterFunc(5*time.Second, cancel)
			}
			if _, over, err := made.attempt(ctx, limit); !over {
				t.Fatalf("the attempt ended with %v", err)
			}
			time.Sleep(2 * time.Second)
			if result := execute(t, client); result.Err != nil || dialed.Load() != test.dialed {
				t.Errorf("after a connection that took %v longer than its attempt, canceled: %v, the next call ended with %s, and the client dialed %d times, want %d", test.late, test.canceled, ended(result), dialed.Load(), test.dialed)
			}
		})
	}
}

func TestAConnectionThatDoesNotGetReadyIsClosed(t *testing.T) {
	const timeout = 500 * time.Millisecond
	// Only the certificate of this server is used.
	lexq := newSecureLexQ(t, decides)
	for _, test := range []struct {
		name string
		// proxy is the scheme of the proxy that the other side is, if it is one, and words is what
		// the other side says once something arrives.
		proxy, words string
		canceled     bool
		// fails says that the attempt ends before its timeout.
		fails bool
	}{
		{name: "a TLS handshake that gets no answer"},
		{name: "a TLS handshake that gets no answer, in a canceled call", canceled: true},
		{name: "a proxy that does not answer", proxy: "http"},
		{name: "a proxy that does not answer, in a canceled call", proxy: "http", canceled: true},
		{name: "a TLS handshake through a proxy that gets no answer", proxy: "http", words: "HTTP/1.1 200 OK\r\n\r\n"},
		{name: "a TLS handshake through a proxy over TLS that gets no answer", proxy: "https", words: "HTTP/1.1 200 OK\r\n\r\n"},
		{name: "a server that does not speak TLS", words: "HTTP/1.1 400 Bad Request\r\n\r\n", fails: true},
		{name: "a proxy that refuses", proxy: "http", words: "HTTP/1.1 403 Forbidden\r\n\r\n", fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				if test.proxy == "https" {
					conn = tls.Server(conn, lexq.TLS)
				}
				defer conn.Close()
				conn.Read(make([]byte, 4096))
				io.WriteString(conn, test.words)
				// This returns once the client closes the connection.
				io.Copy(io.Discard, conn)
			}()

			client := newClient(t, WithBaseURL("https://"+listener.Addr().String()))
			client.calls.sender.tls.RootCAs = lexq.trusted()
			if test.proxy != "" {
				client.calls.sender.proxy = func(*http.Request) (*url.URL, error) {
					return url.Parse(test.proxy + "://" + listener.Addr().String())
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			limit := timeout
			if test.canceled {
				limit = time.Minute
				time.AfterFunc(timeout, cancel)
			}
			if _, over, err := callOf(t, client).attempt(ctx, limit); err == nil || over == test.fails {
				t.Errorf("the attempt ended with %v, and its time was over: %v", err, over)
			}
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Error("the connection stays open for more than 3 seconds after the attempt")
			}
		})
	}
}
