//go:build unix

package lexq

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAnAnswerThatNobodyAskedForDoesNotWaitForTheNextCall(t *testing.T) {
	// Each answer fills the client's buffer to the last byte, so the one behind it, which nobody
	// asked for, is still with the operating system or the TLS session when the next call begins.
	const buffer = 4096
	// With one processor, the next call begins before anything watches the unused connection.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	lexq := newSecureLexQ(t, decides)
	var open atomic.Int32
	for _, scheme := range []string{"http", "https"} {
		client := newClient(t, WithRetries(false), WithBaseURL(scheme+"://"+listen(t, func(conn net.Conn) {
			open.Add(1)
			defer open.Add(-1)
			if scheme == "https" {
				conn = tls.Server(conn, lexq.TLS)
			}
			requests := bufio.NewReader(conn)
			for {
				request, err := http.ReadRequest(requests)
				if err != nil {
					return
				}
				io.Copy(io.Discard, request.Body)
				key := request.Header.Get("Idempotency-Key")
				pad := strings.Repeat("a", buffer-len(decisionText(key, "X: \r\n")))
				io.WriteString(conn, decisionText(key, "X: "+pad+"\r\n")+decisionText("unasked", ""))
			}
		})))
		client.calls.sender.tls.RootCAs = lexq.trusted()
		for call := range 200 {
			key := fmt.Sprint(call)
			result := execute(t, client, WithIdempotencyKey(key))
			if decision, ok := result.Decision(); !ok || decision.TraceID != key {
				t.Fatalf("over %s, call %s got %v", scheme, key, result)
			}
		}
	}
	for end := time.Now().Add(3 * time.Second); open.Load() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections are still open", open.Load())
		}
	}
}
