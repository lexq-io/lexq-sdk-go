// This file tests the example in README.md, which TestTheExampleInTheREADME puts next to it.
package checkout

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lexq-io/lexq-sdk-go"
)

func TestCharge(t *testing.T) {
	const decision = `{"result":"SUCCESS","data":{"traceId":"t","executedAt":"now","totalProcessingTimeMs":1`
	var answer, body, key string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		body, key = string(sent), r.Header.Get("Idempotency-Key")
		io.WriteString(w, answer)
	}))
	defer server.Close()
	client, clientErr = lexq.NewClient("key", lexq.WithBaseURL(server.URL))

	for _, test := range []struct {
		answer  string
		amount  json.Number
		blocked bool
	}{
		{decision + `}}`, "150000", false},
		{decision + `,"mutatedFacts":{"paymentAmount":135000.00}}}`, "135000.00", false},
		{decision + `,"generatedVariables":{"isBlocked":true}}}`, "150000", true},
		{decision + `,"mutatedFacts":{"isBlocked":true}}}`, "150000", true},
		{decision + `,"inputFacts":{"isBlocked":true}}}`, "150000", true},
		{decision + `,"inputFacts":{"isBlocked":false}}}`, "150000", false},
		{`{"result":"ERROR","errorCode":"P-015"}`, "150000", false},
	} {
		answer = test.answer
		amount, blocked, err := charge(t.Context(), "group-1", "42", "customer-1", "150000")
		if err != nil || amount != test.amount || blocked != test.blocked {
			t.Errorf("%s gave %s, %v, and %v, want %s and %v", answer, amount, blocked, err, test.amount, test.blocked)
		}
	}
	if want := `{"facts":{"customerTier":"VIP","paymentAmount":150000},"contexts":{"trafficKey":"customer-1"}}`; body != want || key != "checkout-42" {
		t.Errorf("the example sent %s with the key %s, want %s with checkout-42", body, key, want)
	}
}
