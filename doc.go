// Package lexq calls the execution API of LexQ (https://lexq.io).
//
// A backend service sends facts, such as an order's amount and the customer's tier, and LexQ
// evaluates the deployed rules and returns the decision. [Execute] makes that call with a
// deadline, retries, a circuit breaker, and a fallback, which returns the value the service uses
// when the call fails.
package lexq

//go:generate go run ./internal/generatecontract

// version is the version of this module. The client sends it in its User-Agent, and the tag of a
// release is "v" and this version.
const version = "0.1.1"
