package lexq

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// answered makes one attempt against the responder and returns the result.
func answered(t *testing.T, respond http.HandlerFunc) Result[string] {
	t.Helper()
	var result Result[string]
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(respond), WithRetries(false))
		result = execute(t, client)
	})
	return result
}

// The single-group response that the Execution API reference shows
// (https://docs.lexq.io/api/execution.md, "Response"), as the reference writes it.
const documented = `{
  "result": "SUCCESS",
  "data": {
    "traceId": "2e31f2b8-...",
    "executedAt": "2026-04-27T09:44:10.512384Z",
    "totalProcessingTimeMs": 3,
    "inputFacts": {
      "userId": "user_abc",
      "paymentAmount": 150000,
      "customerTier": "VIP"
    },
    "inputContexts": {
      "channel": "mobile-app"
    },
    "mutatedFacts": {
      "paymentAmount": 135000
    },
    "generatedVariables": {
      "paymentAmount__delta": -15000
    },
    "executionTraces": [
      {
        "policyGroupId": "01f2b274-...",
        "policyVersionId": "a6062090-...",
        "ruleId": "3b16ced1-...",
        "ruleName": "VIP 10% Discount",
        "matched": true,
        "matchExpression": "(customerTier == 'VIP') && (paymentAmount >= 100000)",
        "generatedActions": [
          {
            "type": "MUTATE_FACT",
            "parameters": { "method": "PERCENTAGE", "operand": 10, "operator": "SUB", "targetVar": "paymentAmount" }
          }
        ]
      }
    ],
    "decisionTraces": [
      {
        "ruleId": "3b16ced1-...",
        "ruleName": "VIP 10% Discount",
        "policyGroupId": "01f2b274-...",
        "policyVersionId": "a6062090-...",
        "status": "SELECTED",
        "reasonCode": "FINAL_WINNER",
        "reasonDetail": null
      }
    ]
  }
}`

func TestADecisionHoldsEveryFieldLexQSent(t *testing.T) {
	result := answered(t, raw(200, documented))
	decision, ok := result.Decision()
	if !ok || result.Source != SourceLexQ {
		t.Fatalf("got %v, want a decision", result)
	}
	trace := func(rest map[string]any) map[string]any {
		maps.Copy(rest, map[string]any{"policyGroupId": "01f2b274-...", "policyVersionId": "a6062090-...", "ruleId": "3b16ced1-...", "ruleName": "VIP 10% Discount"})
		return rest
	}
	want := Decision{
		TraceID:               "2e31f2b8-...",
		ExecutedAt:            "2026-04-27T09:44:10.512384Z",
		TotalProcessingTimeMs: 3,
		InputFacts:            map[string]any{"userId": "user_abc", "paymentAmount": json.Number("150000"), "customerTier": "VIP"},
		InputContexts:         map[string]any{"channel": "mobile-app"},
		MutatedFacts:          map[string]any{"paymentAmount": json.Number("135000")},
		GeneratedVariables:    map[string]any{"paymentAmount__delta": json.Number("-15000")},
		ExecutionTraces: []map[string]any{trace(map[string]any{
			"matched":         true,
			"matchExpression": "(customerTier == 'VIP') && (paymentAmount >= 100000)",
			"generatedActions": []any{map[string]any{
				"type":       "MUTATE_FACT",
				"parameters": map[string]any{"method": "PERCENTAGE", "operand": json.Number("10"), "operator": "SUB", "targetVar": "paymentAmount"},
			}},
		})},
		DecisionTraces: []map[string]any{trace(map[string]any{"status": "SELECTED", "reasonCode": "FINAL_WINNER", "reasonDetail": nil})},
	}
	want.Data = map[string]any{
		"traceId":               want.TraceID,
		"executedAt":            want.ExecutedAt,
		"totalProcessingTimeMs": int64(3),
		"inputFacts":            want.InputFacts,
		"inputContexts":         want.InputContexts,
		"mutatedFacts":          want.MutatedFacts,
		"generatedVariables":    want.GeneratedVariables,
		"executionTraces":       []any{want.ExecutionTraces[0]},
		"decisionTraces":        []any{want.DecisionTraces[0]},
	}
	if !reflect.DeepEqual(*decision, want) {
		t.Errorf("got %#v, want %#v", decision.Data, want.Data)
	}
}

func TestAnAmountGoesOutAndComesBackWithEveryDigit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var client *Client
		var fake *fakeLexQ
		// This LexQ sends the facts back in each layer and in a trace, and the contexts as they came.
		client, fake = connect(t, answers(func(w http.ResponseWriter, _ *http.Request) {
			var sent struct{ Facts, Contexts json.RawMessage }
			if err := json.Unmarshal([]byte(fake.requests()[0].body), &sent); err != nil {
				t.Error(err)
			}
			fmt.Fprintf(w, `{"result":"SUCCESS","data":{"traceId":"t","executedAt":"now","totalProcessingTimeMs":1,"inputFacts":%[1]s,"mutatedFacts":%[1]s,"generatedVariables":%[1]s,"executionTraces":[%[1]s],"inputContexts":%[2]s}}`, sent.Facts, sent.Contexts)
		}))
		facts := map[string]any{"amount": json.Number("12345678901234567890123456789012345678.90"), "text": "150000", "half of a pair": "\xed\xa0\xbd"}
		contexts := map[string]any{"limit": json.Number("0.000000000000000000000000000000000000010")}
		decision, ok := executeWith(t, client, facts, WithContexts(contexts)).Decision()
		if !ok {
			t.Fatal("got no decision")
		}
		for _, layer := range []map[string]any{decision.InputFacts, decision.MutatedFacts, decision.GeneratedVariables, decision.ExecutionTraces[0]} {
			if !maps.Equal(layer, facts) {
				t.Errorf("the facts came back as %v, want %v", layer, facts)
			}
		}
		if !maps.Equal(decision.InputContexts, contexts) {
			t.Errorf("the contexts came back as %v, want %v", decision.InputContexts, contexts)
		}
	})
}

func TestWhatADecisionTakes(t *testing.T) {
	const required = `"traceId":"t","executedAt":"now","totalProcessingTimeMs":1`
	for name, test := range map[string]struct {
		data string
		want func(d *Decision) bool
	}{
		"the layers, the contexts, and the traces left out": {required, func(d *Decision) bool {
			return d.InputFacts != nil && d.InputContexts != nil && d.MutatedFacts != nil && d.GeneratedVariables != nil && d.ExecutionTraces != nil && d.DecisionTraces != nil
		}},
		"the layers, the contexts, and the traces as null": {required + `,"inputFacts":null,"inputContexts":null,"mutatedFacts":null,"generatedVariables":null,"executionTraces":null,"decisionTraces":null`, func(d *Decision) bool {
			return d.InputFacts != nil && d.InputContexts != nil && d.MutatedFacts != nil && d.GeneratedVariables != nil && d.ExecutionTraces != nil && d.DecisionTraces != nil
		}},
		"a field LexQ adds later": {required + `,"later":{"a":[1.50]}`, func(d *Decision) bool {
			return reflect.DeepEqual(d.Data["later"], map[string]any{"a": []any{json.Number("1.50")}})
		}},
		"a field named source": {required + `,"source":"other"`, func(d *Decision) bool { return d.Data["source"] == "other" }},
		"null and unknown values of an enum": {required + `,"decisionTraces":[{"status":null},{"status":"LATER"}]`, func(d *Decision) bool {
			return d.DecisionTraces[0]["status"] == nil && d.DecisionTraces[1]["status"] == "LATER"
		}},
		"a processing time written with an exponent": {`"traceId":"t","executedAt":"now","totalProcessingTimeMs":1.2e1`, func(d *Decision) bool {
			return d.TotalProcessingTimeMs == 12 && d.Data["totalProcessingTimeMs"] == int64(12)
		}},
		"the digits and the scale of a number in a trace": {required + `,"executionTraces":[{"generatedActions":[{"parameters":{"operand":1.50}}]}],"decisionTraces":[{"later":12345678901234567890.10}]`, func(d *Decision) bool {
			return reflect.DeepEqual(d.ExecutionTraces[0]["generatedActions"], []any{map[string]any{"parameters": map[string]any{"operand": json.Number("1.50")}}}) &&
				d.DecisionTraces[0]["later"] == json.Number("12345678901234567890.10")
		}},
		"a block in the generated variables": {required + `,"generatedVariables":{"isBlocked":true,"blockReason":"Too large."}`, func(d *Decision) bool {
			return d.GeneratedVariables["isBlocked"] == true && d.GeneratedVariables["blockReason"] == "Too large."
		}},
	} {
		t.Run(name, func(t *testing.T) {
			result := answered(t, raw(299, `{"result":"SUCCESS","data":{`+test.data+`}}`, "Content-Type", "text/plain"))
			if decision, ok := result.Decision(); !ok || !test.want(decision) {
				t.Errorf("got %v", result)
			}
		})
	}
}

// nested returns a JSON list that nests the given number of levels.
func nested(levels int) string { return strings.Repeat("[", levels) + strings.Repeat("]", levels) }

func TestAnswersThatAreNotDecisions(t *testing.T) {
	const redirect = ", a redirect, which the client does not follow"
	decision := func(fields string) string { return `{"result":"SUCCESS","data":{` + fields + `}}` }
	type notADecision struct {
		name          string
		status        int
		body          string
		message       string
		code, traceID string
	}
	tests := []notADecision{
		{name: "an error", status: 400, body: `{"result":"ERROR","errorCode":"P-015","message":"Missing fact: tier","data":{"traceId":"trace_2-A"}}`, message: "LexQ answered 400 P-015: Missing fact: tier", code: "P-015", traceID: "trace_2-A"},
		{name: "an error on a 200", status: 200, body: `{"result":"ERROR","errorCode":"P-015","message":"m","data":{"traceId":"t"}}`, message: "LexQ answered 200 P-015 without result SUCCESS: m", code: "P-015", traceID: "t"},
		{name: "a 401 without a body", status: 401, body: ``, message: "LexQ answered 401 with a body that is not JSON"},
		{name: "a redirect", status: 302, body: ``, message: "LexQ answered 302" + redirect},
		{name: "a redirect with a code and a trace ID", status: 307, body: `{"result":"ERROR","errorCode":"X-1","message":"m","data":{"traceId":"t"}}`, message: "LexQ answered 307 X-1" + redirect + ": m", code: "X-1", traceID: "t"},
		{name: "a redirect with a decision", status: 307, body: aDecision, message: "LexQ answered 307" + redirect},
		{name: "a redirect with a message and no code", status: 308, body: `{"message":"m"}`, message: "LexQ answered 308" + redirect + ": m"},
		{name: "a decision on a 404", status: 404, body: aDecision, message: "LexQ answered 404 with result SUCCESS, which only a 2xx status can carry"},
		{name: "a decision with a code and a message on a 400", status: 400, body: `{"result":"SUCCESS","errorCode":"X-1","message":"m","data":{"traceId":"t"}}`, message: "LexQ answered 400 X-1 with result SUCCESS, which only a 2xx status can carry: m", code: "X-1"},
		{name: "HTML", status: 502, body: `<html>secret</html>`, message: "LexQ answered 502 with a body that is not JSON"},
		{name: "a list", status: 200, body: `[]`, message: "LexQ answered 200 with JSON that is not an object"},
		{name: "a string", status: 500, body: `"text"`, message: "LexQ answered 500 with JSON that is not an object"},
		{name: "a result other than SUCCESS", status: 200, body: `{"result":"success","data":{}}`, message: "LexQ answered 200 without result SUCCESS"},
		{name: "no result", status: 500, body: `{"timestamp":1}`, message: "LexQ answered 500"},
		{name: "a code and a message without a result", status: 500, body: `{"errorCode":"X-1","message":"m"}`, message: "LexQ answered 500 X-1: m", code: "X-1"},
		{name: "a code, a message, and data without a result on a 200", status: 200, body: `{"errorCode":"X-1","message":"m","data":{"traceId":"t"}}`, message: "LexQ answered 200 X-1 without result SUCCESS: m", code: "X-1"},
		{name: "a decision on a 500", status: 500, body: aDecision, message: "LexQ answered 500 with result SUCCESS, which only a 2xx status can carry"},
		{name: "a success without data", status: 200, body: `{"result":"SUCCESS"}`, message: "LexQ answered 200 with result SUCCESS but no data"},
		{name: "a success without data, with a code and a message", status: 200, body: `{"result":"SUCCESS","errorCode":"X-1","message":"m"}`, message: "LexQ answered 200 X-1 with result SUCCESS but no data: m", code: "X-1"},
		{name: "a success with data that is a list", status: 200, body: `{"result":"SUCCESS","data":[]}`, message: "LexQ answered 200 with result SUCCESS but no data"},
		{name: "a success with a trace ID in data that lacks the rest", status: 200, body: decision(`"traceId":"t"`), message: "LexQ answered 200 with result SUCCESS but a decision without executedAt"},
		{name: "no traceId", status: 200, body: decision(`"executedAt":"now"`), message: "LexQ answered 200 with result SUCCESS but a decision without a traceId"},
		{name: "an empty traceId", status: 200, body: decision(`"traceId":""`), message: "LexQ answered 200 with result SUCCESS but a decision without a traceId"},
		{name: "a traceId that is null", status: 200, body: decision(`"traceId":null`), message: "LexQ answered 200 with result SUCCESS but a decision without a traceId"},
		{name: "a traceId that is a number", status: 200, body: decision(`"traceId":7`), message: "LexQ answered 200 with result SUCCESS but a decision without a traceId"},
		{name: "an empty executedAt", status: 200, body: decision(`"traceId":"t","executedAt":""`), message: "LexQ answered 200 with result SUCCESS but a decision without executedAt"},
		{name: "a processing time that is null", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":null`), message: "LexQ answered 200 with result SUCCESS but a decision whose totalProcessingTimeMs is not a number"},
		{name: "a processing time that an int64 cannot hold", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":9223372036854775808`), message: "LexQ answered 200 with result SUCCESS but a decision whose totalProcessingTimeMs is not a whole number that an int64 holds"},
		{name: "a processing time that is a string", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":"1"`), message: "LexQ answered 200 with result SUCCESS but a decision whose totalProcessingTimeMs is not a number"},
		{name: "a processing time that is not whole", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":1.5`), message: "LexQ answered 200 with result SUCCESS but a decision whose totalProcessingTimeMs is not a whole number that an int64 holds"},
		{name: "a processing time of a billion digits", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":1e999999999`), message: "LexQ answered 200 with result SUCCESS but a decision whose totalProcessingTimeMs is not a whole number that an int64 holds"},
		{name: "traces that are not objects", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":1,"decisionTraces":[1]`), message: "LexQ answered 200 with result SUCCESS but a decision whose decisionTraces is not a list of objects"},
		{name: "traces that are not a list", status: 200, body: decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":1,"executionTraces":{}`), message: "LexQ answered 200 with result SUCCESS but a decision whose executionTraces is not a list of objects"},
		{name: "a code under another key", status: 400, body: `{"result":"ERROR","code":"P-015","message":"m"}`, message: "LexQ answered 400: m"},
		{name: "a code of another form", status: 400, body: `{"result":"ERROR","errorCode":"P 015","message":"m"}`, message: "LexQ answered 400: m"},
		{name: "a code that would break a line", status: 400, body: `{"result":"ERROR","errorCode":"P\n015","message":"m"}`, message: "LexQ answered 400: m"},
		{name: "a code with a digit outside ASCII", status: 400, body: `{"result":"ERROR","errorCode":"P-01\u0665"}`, message: "LexQ answered 400"},
		{name: "a code that is a number", status: 400, body: `{"result":"ERROR","errorCode":15}`, message: "LexQ answered 400"},
		{name: "a code of every kind of character", status: 400, body: `{"result":"ERROR","errorCode":"aZ_0-9"}`, message: "LexQ answered 400 aZ_0-9", code: "aZ_0-9"},
		{name: "an empty code and an empty trace ID", status: 400, body: `{"result":"ERROR","errorCode":"","message":"m","data":{"traceId":""}}`, message: "LexQ answered 400: m"},
		{name: "a code that is too long", status: 400, body: `{"result":"ERROR","errorCode":"` + strings.Repeat("A", 33) + `"}`, message: "LexQ answered 400"},
		{name: "the longest code and trace ID", status: 400, body: `{"result":"ERROR","errorCode":"` + strings.Repeat("A", 32) + `","data":{"traceId":"` + strings.Repeat("b", 64) + `"}}`, message: "LexQ answered 400 " + strings.Repeat("A", 32), code: strings.Repeat("A", 32), traceID: strings.Repeat("b", 64)},
		{name: "a trace ID that is too long", status: 400, body: `{"result":"ERROR","data":{"traceId":"` + strings.Repeat("b", 65) + `"}}`, message: "LexQ answered 400"},
		{name: "a trace ID that would break a line", status: 400, body: `{"result":"ERROR","data":{"traceId":"a\nb"}}`, message: "LexQ answered 400"},
		{name: "a trace ID with a space", status: 400, body: `{"result":"ERROR","data":{"traceId":"a b"}}`, message: "LexQ answered 400"},
		{name: "a trace ID with a digit outside ASCII", status: 400, body: `{"result":"ERROR","data":{"traceId":"t\u0665"}}`, message: "LexQ answered 400"},
		{name: "a trace ID and a message that are numbers", status: 400, body: `{"result":"ERROR","message":1,"data":{"traceId":1}}`, message: "LexQ answered 400"},
		{name: "a message of spaces only", status: 400, body: `{"result":"ERROR","errorCode":"P-015","message":" \n\u2003"}`, message: "LexQ answered 400 P-015", code: "P-015"},
		{name: "a message of several lines", status: 400, body: `{"result":"ERROR","message":" \u2003a\n\r\u202eb\u2028 "}`, message: "LexQ answered 400: a b"},
		{name: "a message that is too long", status: 400, body: `{"result":"ERROR","message":"` + strings.Repeat("a", 1001) + `"}`, message: "LexQ answered 400: " + strings.Repeat("a", 1000) + "..."},
		{name: "a redirect with a body past the size limit", status: 301, body: strings.Repeat(" ", maxResponseBytes+1), message: "LexQ answered 301" + redirect},
		{name: "a redirect with a body nested past the limit", status: 301, body: nested(maxResponseNestingDepth + 1), message: "LexQ answered 301" + redirect},
	}
	for layer, value := range map[string]string{"inputFacts": `[]`, "inputContexts": `[{}]`, "mutatedFacts": `"text"`, "generatedVariables": `1`} {
		tests = append(tests, notADecision{
			name:    layer + " that is no object",
			status:  200,
			body:    decision(`"traceId":"t","executedAt":"now","totalProcessingTimeMs":1,"` + layer + `":` + value),
			message: "LexQ answered 200 with result SUCCESS but a decision whose " + layer + " is not an object",
		})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			failed := failure(answered(t, raw(test.status, test.body)))
			if failed == nil {
				t.Fatal("got a decision")
			}
			if failed.Reason != ReasonResponse || failed.Status != test.status || failed.ErrorCode != test.code || failed.TraceID != test.traceID || failed.Error() != test.message {
				t.Errorf("got %s, %d, %q, %q, and %q", failed.Reason, failed.Status, failed.ErrorCode, failed.TraceID, failed)
			}
		})
	}
}

// inChunks answers with a body that has no Content-Length.
func inChunks(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush()
		io.WriteString(w, body)
	}
}

func TestABodyAtALimitIsADecisionAndOnePastItIsNot(t *testing.T) {
	with := func(value string) string {
		return `{"result":"SUCCESS","data":{"traceId":"t","executedAt":"now","totalProcessingTimeMs":1,"inputFacts":{"a":` + value + `}}}`
	}
	short := with("1")
	for _, test := range []struct {
		name string
		// body returns a body that goes past the limit by the given amount.
		body func(past int) string
		want string
	}{
		{"the size", func(past int) string { return short + strings.Repeat(" ", maxResponseBytes-len(short)+past) }, "LexQ answered 200 with a body larger than 16777216 bytes"},
		// The body, data, and inputFacts take three levels.
		{"the nesting", func(past int) string { return with(nested(512 - 3 + past)) }, "LexQ answered 200 with a body nested deeper than 512 levels"},
		// The sign counts.
		{"the length of a number", func(past int) string { return with("-" + strings.Repeat("1", 10000-1+past)) }, "LexQ answered 200 with a number longer than 10000 characters"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, send := range []func(body string) http.HandlerFunc{
				func(body string) http.HandlerFunc { return raw(200, body) },
				inChunks,
			} {
				if result := answered(t, send(test.body(0))); result.Err != nil {
					t.Errorf("a decision at the limit gave %v", result.Err)
				}
				if result := answered(t, send(test.body(1))); result.Err == nil || result.Err.Error() != test.want {
					t.Errorf("a decision past the limit gave %v, want %q", result, test.want)
				}
			}
		})
	}
}

// countingConn counts the bytes that the client reads.
type countingConn struct {
	net.Conn
	read *atomic.Int64
}

func (c countingConn) Read(into []byte) (int, error) {
	n, err := c.Conn.Read(into)
	c.read.Add(int64(n))
	return n, err
}

func TestABodyPastTheSizeLimitWithoutALengthIsReadNoFurther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := connect(t, answers(func(w http.ResponseWriter, _ *http.Request) {
			chunk := []byte(strings.Repeat(" ", 64<<10))
			for {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}), WithRetries(false))
		var read atomic.Int64
		open := client.calls.sender.dial
		client.calls.sender.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := open(ctx, network, address)
			return countingConn{conn, &read}, err
		}
		result := execute(t, client)
		if want := "LexQ answered 200 with a body larger than 16777216 bytes"; result.Err == nil || result.Err.Error() != want {
			t.Errorf("got %v, want %q", result.Err, want)
		}
		// Whatever still reads gets a second to do so.
		time.Sleep(time.Second)
		if past := read.Load() - maxResponseBytes; past > 32<<10 {
			t.Errorf("the client read %d bytes past the limit", past)
		}
	})
}

func TestABodyDeclaredPastTheSizeLimitIsNotRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := connectRaw(t, func(conn net.Conn) bool {
			fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", maxResponseBytes+1)
			// The body never comes, so a client that waited for it would time out.
			return true
		})
		if want := "LexQ answered 200 with a body larger than 16777216 bytes"; execute(t, client).Err.Error() != want {
			t.Errorf("got %v, want %q", execute(t, client).Err, want)
		}
	})
}

func TestInterimAnswersAreSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := connectRaw(t, func(conn net.Conn) bool {
			for range 200 {
				fmt.Fprint(conn, "HTTP/1.1 100 Continue\r\n\r\n")
			}
			fmt.Fprint(conn, "HTTP/1.1 102 Processing\r\n\r\nHTTP/1.1 199 Later\r\n\r\n")
			// Together, these are larger than the headers that the client takes for one answer.
			for range 3 {
				fmt.Fprintf(conn, "HTTP/1.1 103 Early Hints\r\nLink: </%s>\r\n\r\n", strings.Repeat("a", maxHeaderBytes/2))
			}
			fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(aDecision), aDecision)
			return true
		})
		if got := ended(execute(t, client)); got != "decision" {
			t.Errorf("the call ended with %s", got)
		}
	})
}

func TestHeadersAtTheLimitArriveAndHeadersPastItDoNot(t *testing.T) {
	for more, want := range map[int]string{0: "decision", 1: "could not reach LexQ: the headers of the answer are larger than 1 MiB"} {
		for _, interim := range []string{"", "HTTP/1.1 103 Early Hints\r\n\r\n"} {
			synctest.Test(t, func(t *testing.T) {
				client := connectRaw(t, func(conn net.Conn) bool {
					const end = "\r\n\r\n"
					headers, _, _ := strings.Cut(decisionText("t", "X: \r\n"), end)
					pad := strings.Repeat("a", maxHeaderBytes+more-len(headers)-len(end))
					io.WriteString(conn, interim+decisionText("t", "X: "+pad+"\r\n"))
					return true
				}, WithRetries(false))
				result, got := execute(t, client), "decision"
				if result.Err != nil {
					got = result.Err.Error()
				}
				if got != want {
					t.Errorf("headers %d bytes past the limit after %q gave %q, want %q", more, interim, got, want)
				}
			})
		}
	}
}

func TestAnswersThatAreNotWhole(t *testing.T) {
	const closed = "could not reach LexQ: the connection closed before the whole answer arrived"
	const switches = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	for name, test := range map[string]struct{ answer, message string }{
		"a protocol the client did not ask for": {switches, "could not reach LexQ: 101 Switching Protocols"},
		"an interim answer before that":         {"HTTP/1.1 103 Early Hints\r\n\r\n" + switches, "could not reach LexQ: 101 Switching Protocols"},
		"no answer":                             {"", closed},
		"half the headers":                      {"HTTP/1.1 200 OK\r\nContent-Length: 1", closed},
		"half the body":                         {"HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{", closed},
		"half a chunk":                          {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n{", closed},
		"something other than HTTP":             {"secret\r\n\r\n", "could not reach LexQ: the HTTP exchange failed"},
		"a chunk size that is no number":        {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nsecret\r\n", "could not reach LexQ: the HTTP exchange failed"},
		"a negative chunk size":                 {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n-1\r\n", "could not reach LexQ: the HTTP exchange failed"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := connectRaw(t, func(conn net.Conn) bool {
					fmt.Fprint(conn, test.answer)
					return false
				}, WithRetries(false))
				failed := failure(execute(t, client))
				if failed.Reason != ReasonConnection || failed.Error() != test.message || failed.Status != 0 {
					t.Errorf("got %s, %d, and %q, want %q", failed.Reason, failed.Status, failed, test.message)
				}
			})
		})
	}
}

func TestWhatIsPrintedShowsNoFact(t *testing.T) {
	decided := answered(t, raw(200, `{"result":"SUCCESS","data":{"traceId":"t\n1","executedAt":"now","totalProcessingTimeMs":1,"inputFacts":{"a":"secret"}}}`))
	decision, _ := decided.Decision()
	fallback := answered(t, fails(400, "P-015"))
	fallback.Value = "secret"
	for _, test := range []struct {
		value any
		want  string
	}{
		{decided, `lexq.Result(lexq, traceId="t\n1")`},
		{fallback, `lexq.Result(fallback, reason=response)`},
		{decision, `lexq.Decision(traceId="t\n1")`},
		{*decision, `lexq.Decision(traceId="t\n1")`},
		{Result[string]{}, `lexq.Result()`},
	} {
		for _, form := range []string{"%v", "%+v", "%#v", "%s"} {
			if got := fmt.Sprintf(form, test.value); got != test.want {
				t.Errorf("%s printed %s, want %s", form, got, test.want)
			}
		}
		var out strings.Builder
		slog.New(slog.NewJSONHandler(&out, nil)).Info("m", "value", test.value)
		if strings.Contains(out.String(), "secret") {
			t.Errorf("slog wrote %s", out.String())
		}
	}
	if written, err := json.Marshal(decided); err != nil || strings.Contains(string(written), "secret") {
		t.Errorf("encoding/json wrote %s and gave %v", written, err)
	}
}
