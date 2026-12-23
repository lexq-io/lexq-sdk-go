package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestContractIsWhatThisCommandWrites(t *testing.T) {
	want, err := render(read(t, "../../spec/values.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(t, "../../contract.go"), want) {
		t.Error("contract.go is not what this command writes from spec/values.json. Run go generate in the root of the repository.")
	}
}

func TestValuesOfAnotherFormFail(t *testing.T) {
	values := string(read(t, "../../spec/values.json"))
	for _, test := range []struct{ name, old, new, message string }{
		{"a default this command does not list", `"maxAttempts": 4,`, `"maxAttempts": 4, "maxTries": 4,`, "does not list the default maxTries"},
		{"a missing default", `"maxAttempts": 4,`, ``, "maxAttempts is missing"},
		{"a number that is zero", `"maxAttempts": 4,`, `"maxAttempts": 0,`, "maxAttempts is missing or has a form"},
		{"a number that is a string", `"maxAttempts": 4,`, `"maxAttempts": "4",`, "maxAttempts is missing or has a form"},
		{"a base URL without https", `"https://api.lexq.io"`, `"http://api.lexq.io"`, "baseUrl is missing or has a form"},
		{"a range that ends before it starts", `"maxMs": 100`, `"maxMs": 10`, "backoff is missing or has a form"},
		{"a range with a value this command does not read", `"maxMs": 100`, `"maxMs": 100, "factor": 2`, "backoff is missing or has a form"},
		{"a missing constant", `"MAX_REQUEST_NESTING_DEPTH": 32,`, ``, "MAX_REQUEST_NESTING_DEPTH is missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if strings.Count(values, test.old) != 1 {
				t.Fatalf("spec/values.json does not hold %s once", test.old)
			}
			_, err := render([]byte(strings.Replace(values, test.old, test.new, 1)))
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Errorf("got %v, want an error with %q", err, test.message)
			}
		})
	}
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return content
}
