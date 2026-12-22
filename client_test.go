package lexq

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"
	"testing/synctest"
)

func TestTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides))
		_, err := Execute(t.Context(), client, "group-1", map[string]any{"amount": 1}, func(failed *Error) (int, error) { return 0, failed }, WithIdempotencyKey("key-1"))
		if err != nil {
			t.Fatal(err)
		}
		request := fake.requests()[0]
		if request.Method != "POST" || request.RequestURI != "/api/v1/execution/groups/group-1" || request.Host != "localhost" || request.Proto != "HTTP/1.1" {
			t.Errorf("the client sent %s %s to %s over %s", request.Method, request.RequestURI, request.Host, request.Proto)
		}
		want := http.Header{
			"Accept":          {"application/json"},
			"Content-Type":    {"application/json"},
			"Content-Length":  {"22"},
			"Idempotency-Key": {"key-1"},
			"User-Agent":      {"lexq-sdk-go/" + version},
			"X-Api-Key":       {testKey},
		}
		if !maps.EqualFunc(request.Header, want, func(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }) {
			t.Errorf("the client sent the headers %v, want %v", request.Header, want)
		}
		if want := `{"facts":{"amount":1}}`; request.body != want {
			t.Errorf("the client sent %s, want %s", request.body, want)
		}
	})
}

func TestTheContextsGoOutWhenTheCallHasThem(t *testing.T) {
	for _, test := range []struct {
		contexts map[string]any
		want     string
	}{
		{nil, `{"facts":{}}`},
		{map[string]any{}, `{"facts":{},"contexts":{}}`},
		{map[string]any{"trafficKey": "k"}, `{"facts":{},"contexts":{"trafficKey":"k"}}`},
	} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(decides))
			execute(t, client, WithContexts(test.contexts))
			if got := fake.requests()[0].body; got != test.want {
				t.Errorf("the client sent %s, want %s", got, test.want)
			}
		})
	}
}

func TestThePath(t *testing.T) {
	for _, test := range []struct{ base, groupID, want string }{
		{"http://localhost", "a b/c?d#e%f+g~€;h,i", "/api/v1/execution/groups/a%20b%2Fc%3Fd%23e%25f+g~%E2%82%AC%3Bh%2Ci"},
		{"http://localhost", "...", "/api/v1/execution/groups/..."},
		{"http://localhost", "%2F", "/api/v1/execution/groups/%252F"},
		{"http://localhost/", "g", "/api/v1/execution/groups/g"},
		{"http://localhost/a%2Fb/c//", "g", "/a%2Fb/c/api/v1/execution/groups/g"},
		{"http://localhost:", "g", "/api/v1/execution/groups/g"},
	} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(decides), WithBaseURL(test.base))
			_, err := Execute(t.Context(), client, test.groupID, nil, func(failed *Error) (int, error) { return 0, failed })
			if err != nil {
				t.Fatal(err)
			}
			if got := fake.requests()[0].RequestURI; got != test.want {
				t.Errorf("the group %q under %s has the path %s, want %s", test.groupID, test.base, got, test.want)
			}
		})
	}
}

func TestIdempotencyKeys(t *testing.T) {
	const printable = "the idempotency key must be printable ASCII with no space at either end, so a header carries it unchanged. Hash an ID that is not ASCII first"
	for key, want := range map[string]string{
		"a b~!":                  "",
		strings.Repeat("k", 300): "",
		"":                       "the idempotency key is empty",
		" a":                     printable,
		"a ":                     printable,
		"a\nb":                   printable,
		"a\tb":                   printable,
		"\u00e9":                 printable,
		"a\x7f":                  printable,
	} {
		synctest.Test(t, func(t *testing.T) {
			client, fake := connect(t, answers(decides))
			result := execute(t, client, WithIdempotencyKey(key))
			if want == "" {
				if result.Err != nil || fake.requests()[0].Header.Get("Idempotency-Key") != key {
					t.Errorf("the key %q gave %v", key, result)
				}
				return
			}
			failed := failure(result)
			if failed.Reason != ReasonInvalidInput || failed.Error() != want || failed.IdempotencyKey != "" || failed.Attempts != nil || errors.Unwrap(failed) == nil || len(fake.requests()) != 0 {
				t.Errorf("the key %q gave %s, %q, and the key %q", key, failed.Reason, failed, failed.IdempotencyKey)
			}
		})
	}
}

func TestARefusedValueNamesItsKeyPathAndNotItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, fake := connect(t, answers(decides))
		result := executeWith(t, client, map[string]any{"items": []any{"secret", []byte("secret")}}, WithIdempotencyKey("key-1"))
		failed := failure(result)
		if want := "facts.items[1] has type []uint8, which the client does not send"; failed.Reason != ReasonInvalidInput || failed.Error() != want || failed.IdempotencyKey != "key-1" || errors.Unwrap(failed).Error() != want || len(fake.requests()) != 0 {
			t.Errorf("got %s and %q, want %q", failed.Reason, failed, want)
		}
	})
}

func TestBaseURLs(t *testing.T) {
	const (
		absolute = "must be an absolute URL, such as https://api.lexq.io"
		https    = "must use https. Plain http is accepted only for localhost, 127.0.0.1, and [::1]"
		host     = "must have an IP address or a valid DNS name as its host"
		query    = "must not have a query or a fragment"
		port     = "must have a port from 1 to 65535"
	)
	for baseURL, problem := range map[string]string{
		"https://api.lexq.io":             "",
		"HTTPS://API.LEXQ.IO:8443/prefix": "",
		"http://localhost":                "",
		"http://LOCALHOST:8080":           "",
		"http://127.0.0.1:1":              "",
		"http://[::1]:8080/":              "",
		"https://api.lexq.io.":            "",
		"https://192.0.2.1":               "",
		"https://[2001:db8::1]":           "",
		"https://api..lexq.io":            host,
		"https://.lexq.io":                host,
		"https://api.lexq.io..":           host,
		"https://.":                       host,
		"http://[::2]":                    https,
		"http://api.lexq.io":              https,
		"http://127.0.0.2":                https,
		"http://localhost.example.com":    https,
		"ftp://api.lexq.io":               https,
		"ftp://localhost":                 https,
		"/api":                            absolute,
		"mailto:a@b.c":                    absolute,
		"api.lexq.io":                     absolute,
		"//api.lexq.io":                   absolute,
		"https:api.lexq.io":               absolute,
		"https://":                        absolute,
		"https://:443":                    absolute,
		"":                                absolute,
		"https://api.lexq.io/a b":         absolute,
		"https://api.lexq.io/\u20ac":      absolute,
		"https://[::1":                    absolute,
		"https://api.lexq.io:port":        absolute,
		"https://api.lexq.io:0":           port,
		"https://api.lexq.io:65536":       port,
		"https://api.lexq.io/?q=1":        query,
		"https://api.lexq.io?":            query,
		"https://api.lexq.io/#top":        query,
		"https://user:secret@api.lexq.io": "must not carry credentials. Give the API key to NewClient",

		"https://" + strings.Repeat("a", 63) + ".io": "",
		"https://" + strings.Repeat("a", 64) + ".io": host,
	} {
		_, err := NewClient(testKey, WithBaseURL(baseURL))
		if problem == "" {
			if err != nil {
				t.Errorf("%q gave %v", baseURL, err)
			}
			continue
		}
		if want := "lexq: invalid argument: the base URL " + problem; !errors.Is(err, ErrInvalidArgument) || err.Error() != want {
			t.Errorf("%q gave %v, want %s", baseURL, err, want)
		}
	}
	if got := newClient(t).calls.baseURL; got != "https://api.lexq.io" {
		t.Errorf("without a base URL, calls go to %s", got)
	}
}

func TestOptionsOutOfRange(t *testing.T) {
	for _, test := range []struct {
		option ClientOption
		want   string
	}{
		{WithDeadline(0), "the deadline must be more than 0"},
		{WithDeadline(-1), "the deadline must be more than 0"},
		{WithAttemptTimeout(0), "the attempt timeout must be more than 0"},
		{WithAttemptTimeout(-1), "the attempt timeout must be more than 0"},
		{WithBreakerCooldown(0), "the breaker cool-down must be more than 0"},
		{WithBreakerCooldown(-1), "the breaker cool-down must be more than 0"},
		{WithBreakerThreshold(0), "the breaker threshold must be at least 1"},
		{WithBreakerThreshold(-1), "the breaker threshold must be at least 1"},
		{nil, "an option is nil"},
	} {
		if client, err := NewClient(testKey, test.option); client != nil || !errors.Is(err, ErrInvalidArgument) || err.Error() != "lexq: invalid argument: "+test.want {
			t.Errorf("got %v, want %s", err, test.want)
		}
	}
	const want = "lexq: invalid argument: the API key must be a LexQ API key: printable ASCII with no spaces"
	for _, apiKey := range []string{"", "a secret", " key", "key\n", "key\t", "k\u20acy", "key\x00", "key\x7f"} {
		if client, err := NewClient(apiKey); client != nil || !errors.Is(err, ErrInvalidArgument) || err.Error() != want {
			t.Errorf("the API key %q gave %v", apiKey, err)
		}
	}
}

func TestTheClientDoesNotStartWhereTheKeyWouldReachUsers(t *testing.T) {
	defer func(was string) { goos = was }(goos)
	for _, goos = range []string{"js", "android", "ios"} {
		if client, err := NewClient(testKey); client != nil || !errors.Is(err, errors.ErrUnsupported) || !strings.HasPrefix(err.Error(), "lexq: a client runs on a server only: ") {
			t.Errorf("on %s, NewClient gave %v", goos, err)
		}
	}
	for _, goos = range []string{"linux", "darwin", "windows", "freebsd"} {
		if _, err := NewClient(testKey); err != nil {
			t.Errorf("on %s, NewClient gave %v", goos, err)
		}
	}
}

func TestNothingPrintsTheAPIKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(fails(401, "A-003"), fails(503, "")), WithRetries(false))
		values := []any{client, *client, client.calls, client.calls.sender, execute(t, client).Err, execute(t, client).Err}
		for _, value := range values {
			for form, shown := range forms(value) {
				if strings.Contains(shown, testKey) {
					t.Errorf("%s of a %T shows the API key", form, value)
				}
			}
		}
	})
}

// forms returns what a program that logs the value could write.
func forms(value any) map[string]string {
	shown := map[string]string{}
	for _, form := range []string{"%v", "%+v", "%#v"} {
		shown[form] = fmt.Sprintf(form, value)
	}
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("m", "value", value)
	shown["log/slog"] = logged.String()
	return shown
}

func TestAnErrorShowsNeitherAFactNorABody(t *testing.T) {
	for _, respond := range []http.HandlerFunc{
		raw(502, `<html>secret</html>`),
		raw(400, `{"result":"ERROR","errorCode":"P-015","message":"m","data":{"a":"secret"}}`),
		raw(200, `{"result":"SUCCESS","data":{"traceId":"t","inputFacts":{"a":"secret"}}}`),
		drops,
	} {
		synctest.Test(t, func(t *testing.T) {
			client, _ := connect(t, answers(respond), WithRetries(false))
			failed := failure(executeWith(t, client, map[string]any{"a": "secret"}))
			for form, shown := range forms(failed) {
				if strings.Contains(shown, "secret") {
					t.Errorf("%s wrote %s", form, shown)
				}
			}
		})
	}
}

func TestATraceInTheCallersContextDoesNotSeeTheAPIKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(decides))
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			WroteHeaderField: func(name string, values []string) { t.Errorf("the trace saw %s: %v", name, values) },
			Got1xxResponse:   func(int, textproto.MIMEHeader) error { return errors.New("stopped by the caller") },
		})
		if _, err := Execute(ctx, client, "g", nil, func(failed *Error) (int, error) { return 0, failed }); err != nil {
			t.Error(err)
		}
	})
}
