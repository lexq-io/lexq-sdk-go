# LexQ Go SDK

The Go client for the [LexQ](https://lexq.io) execution API. It needs Go 1.26 or later and
nothing outside Go's standard library.

```sh
go get github.com/lexq-io/lexq-sdk-go@v0.1.1
```

The [Execution API reference](https://docs.lexq.io/api/execution) describes the API this
package calls, and
[When LexQ Is Slow or Unavailable](https://docs.lexq.io/api/execution#when-lexq-is-slow-or-unavailable)
covers what to do when a call fails.

Your backend sends facts, such as an order's amount, and LexQ evaluates your rules and
returns the decision. This package makes that call, with four safeguards:

- Every call has a deadline that covers its retries.
- An attempt that times out or hits a temporary error is sent again with the same
  `Idempotency-Key`. If LexQ has already finished an earlier attempt successfully, it
  returns that result instead of running the decision again, unless a fault on LexQ's side
  keeps it from finding that result. LexQ may have run an attempt that timed out, lost its
  connection, or got a `502` or `504`, so these failures share one retry per call. An
  attempt that could not connect, or got back something other than an HTTP answer the
  client can read, such as a `101`, counts as one of them. After a `503`, a `429`, or
  `I-002`, the call tries again while its deadline and the limit of 4 attempts allow. In an
  organization that uses
  [Fail-open](https://docs.lexq.io/glossary#billing-and-infrastructure), LexQ keeps
  running calls through some outages in its own infrastructure. If the first attempt or a
  retry arrives during an outage that keeps LexQ from checking whether the key is already
  in use, a retry that arrives before LexQ has finished an earlier attempt may run the
  decision again and be billed as a new call.
- A circuit breaker stops calling LexQ for a while when calls keep failing.
- Every call requires a fallback, which returns the value your service uses when the call
  fails.

[spec/SPEC.md](spec/SPEC.md) spells out each safeguard and how the package reads LexQ's
responses. It is an unchanged copy of one version of the LexQ SDK specification.
[CONTRACT.md](CONTRACT.md) says which version that is, where the package does not yet do
what that version says, and how the specification maps onto Go.

## Usage

Run the client on a server. `NewClient` fails in a web page, on Android, and on iOS, where
the API key would reach every user of the page or the app. It also fails in Node.js, where
`GOOS` is `js` as in a web page. Keep the client out of a desktop app, or any other app that
runs on its users' own machines, because the key would reach them too. The client starts
there, because it cannot tell such an app from a server.

```go
package checkout

import (
	"context"
	"encoding/json"
	"os"

	lexq "github.com/lexq-io/lexq-sdk-go"
)

// Create one client and share it: its circuit breaker and connections belong to it.
var client, clientErr = lexq.NewClient(os.Getenv("LEXQ_API_KEY"))

// charge returns what to charge for an order, and whether a rule blocked it.
func charge(ctx context.Context, groupID, orderID, customerKey string, amount json.Number) (json.Number, bool, error) {
	if clientErr != nil {
		return "", false, clientErr
	}
	result, err := lexq.Execute(ctx, client, groupID,
		map[string]any{"paymentAmount": amount, "customerTier": "VIP"},
		// What your service does when the call fails: here, charge the full amount.
		func(failed *lexq.Error) (json.Number, error) { return amount, nil },
		// A/B routing reads trafficKey from the contexts. In the facts it is ignored.
		// Make it a surrogate key or a keyed hash, never an email address or a phone number.
		// Send it as a string: as JSON numbers, 109 and 109.0 can get different versions.
		lexq.WithContexts(map[string]any{"trafficKey": customerKey}),
		lexq.WithIdempotencyKey("checkout-"+orderID),
	)
	if err != nil {
		// The context was canceled, or an argument is out of range.
		return "", false, err
	}
	decision, ok := result.Decision()
	if !ok {
		// The fallback ran, and result.Err says why the call failed.
		return result.Value, false, nil
	}

	// Store decision.TraceID with the order.
	// A rule that changed paymentAmount put the new value in MutatedFacts.
	if changed, ok := decision.MutatedFacts["paymentAmount"].(json.Number); ok {
		amount = changed
	}
	// A BLOCK action does not fail the call. It sets isBlocked: true in one of the layers.
	blocked := decision.GeneratedVariables["isBlocked"] == true ||
		decision.MutatedFacts["isBlocked"] == true ||
		decision.InputFacts["isBlocked"] == true
	// decision.DecisionTraces says why each rule LexQ evaluated fired or did not.
	return amount, blocked, nil
}
```

`Execute` returns a `Result`. Its `Decision` method returns LexQ's decision and `true`, or `nil`
and `false` when the fallback ran. A `Decision` carries LexQ's `data` as it came back: `Data`
holds every field, including any that LexQ adds later, and each field that the
[Execution API reference](https://docs.lexq.io/api/execution) shows in `data` for
single-group execution is also a field of `Decision`. The facts come in three layers:
`InputFacts` as LexQ received them, `MutatedFacts` with the new value of each fact the
request sent that a rule changed, and `GeneratedVariables` with the keys the request did not
send, such as a `SET_FACT` target. A `MUTATE_FACT` that changes `paymentAmount` also adds
`paymentAmount__delta` to `GeneratedVariables`: the net change from the value the request
sent, not the new value. The field for a layer, the contexts, or a trace list is empty when
LexQ leaves it out or sends `null`.

To send a decision's facts in a later call, take each value from `MutatedFacts` or
`GeneratedVariables` when it is there and from `InputFacts` otherwise, and leave out
`isBlocked` and the keys that end in `__delta`. LexQ answers `400` (`P-068`) when a key
that ends in `__delta` is directly under `facts`, and the fallback runs. Send an earlier
block under another key, such as `previouslyBlocked`: a request that sends
`isBlocked: true` looks blocked whether or not a rule blocked it.

Every number in a decision's facts, contexts, and traces is a `json.Number` that holds the
text LexQ wrote, so `1.50` stays `1.50`. `TotalProcessingTimeMs` is an `int64`. A
`json.Number` is a string to Go, so `==`, `<`, and `+` work on the text: `20` and `20.0`
differ, and `9000` comes after `10000`. To compare two numbers by value or to calculate with
them, read each into a `big.Rat` with `SetString`. A `float64` can lose digits. To send an
exact amount, pass a `json.Number`. A `float64` goes out as `encoding/json` writes it, so
`0.1` goes out as `0.1` and `0.0000001` as `1e-7`.
[CONTRACT.md](CONTRACT.md#rules-only-go-has) lists the types the client sends and those it
refuses. A string such as `"150000"` stays a string, and when an enabled rule reads a fact
registered as NUMBER, LexQ can answer it with `400` (`P-060`).

To send a fact you have no value for, put `nil` in its place. LexQ keeps the key, but a
condition on a `null` value does not match, even in a rule that blocks. Make sure the group
still decides such a request, as
[When an input is null](https://docs.lexq.io/guides/policy-rules#when-an-input-is-null)
shows. If an enabled rule reads a key that the facts leave out, LexQ answers `400`
(`P-015`) and the call uses the fallback.
[Required vs Optional Facts](https://docs.lexq.io/guides/fact-definitions#required-vs-optional-facts)
says which keys a request must send, and what happens when a `MUTATE_FACT` target is
`null`.

LexQ stores the whole `contexts` object and the idempotency key with the execution, so keep
personal data out of both. An idempotency key is one or more printable ASCII characters
with no space at either end, and LexQ takes up to 255 of them, so hash an ID that is longer
or not ASCII. A call that repeats a key has to be the same request: for 24 hours after a
decision, LexQ answers `409` (`I-001`) when the group, the facts, or the contexts differ,
even only in the order of a list or in how a number is written. Go ranges over a map in no
fixed order, so sort a list that you make from one.

By default a call has a 15-second deadline and 10 seconds per attempt. Pass
`WithDeadline` to `Execute` for a request that cannot wait that long, or give its context an
earlier deadline. Keep the deadline longer than it takes to open a connection to LexQ and
get an answer: a call that finds no open connection free has to open one first. The deadline
covers every attempt and every wait between them, but not the fallback. When the deadline
runs out after a request was sent, LexQ may still finish and bill that decision. If it
succeeded, repeating the call within 24 hours with the error's `IdempotencyKey` returns it
instead of running it again, unless a fault on LexQ's side keeps LexQ from finding it.
[Retrying a Failed Call](https://docs.lexq.io/api/execution#retrying-a-failed-call) says
what a repeat gets otherwise.

Canceling the context of a call stops the attempt in flight. `Execute` then returns
`context.Canceled`, and the fallback does not run. Such a call does not report its
idempotency key, so pass your own with `WithIdempotencyKey` when you may cancel a call but
still want its decision.

A call that makes an attempt counts toward the circuit breaker when its deadline runs out,
or its last attempt times out, cannot connect, loses its connection, gets back something
other than an HTTP answer the client can read, such as a `101` that switches protocols, or
gets a 5xx that does not carry `P-003`. `P-003` means an action of one of your rules
failed, not that LexQ is down. A call that ends with any other answer, such as a decision,
sets the count back to zero. By default, after 5 counted calls in a row, calls go
straight to the fallback for 10 seconds, and then one trial call goes through while the
others still get the fallback. If the trial counts, the breaker opens again. If the trial
ends with an answer that does not count, the breaker closes. If the trial makes no attempt
or is canceled, the next call is the trial.

The fallback receives a `*lexq.Error`. `result.Err` holds it as an `error`, and
`errors.AsType[*lexq.Error]` returns it from there. `Reason` says why the call ended without
LexQ's decision, and `Status` and `ErrorCode` hold the HTTP status and `errorCode` of the
answer that ended the call, if an answer did. When that answer reports a failed execution
that LexQ recorded, such as one that got `P-015`, `TraceID` holds the trace ID of its record:
store it as you would a decision's `TraceID`. A `500` with `C-004` carries no trace ID.
`Attempts` lists every attempt, and `IdempotencyKey` holds the key the call used, unless
the key itself was refused. The message is one line and can include LexQ's own message.
The client itself puts neither the API key nor a raw response body in it. When the client
refuses a value in the facts or the contexts, the message names it by its key path, such as
`facts.items[3]`, instead of quoting it. The package logs nothing.

`Execute` waits for the answer, and runs the fallback on the goroutine that called it. One
client is safe to call from many goroutines at once, and those calls share its circuit
breaker and its connections. The client keeps connections open between calls, each for at
most 30 seconds without use. It connects through the proxy that the environment variable
`HTTPS_PROXY` names, unless `NO_PROXY` lists LexQ's host. It cannot use a SOCKS proxy. The
[package documentation](https://pkg.go.dev/github.com/lexq-io/lexq-sdk-go) lists every
option and its default.

## Development

The tests need Go 1.26 or later:

```sh
go test ./...
```

They also check that the copies in `spec/` match the SHA-256 values in `spec/spec.lock`,
that `CONTRACT.md` names the version the lock records, that `contract.go` is what
`go generate` writes from `spec/values.json`, and that the documentation states those
values. CI runs them on Linux with `-race`, and on macOS and Windows. It also runs
`gofmt -l .` and `go vet ./...`.

## Maintenance

I'm Sanghyun Park, and I maintain this package. I write most of it with AI coding
tools, mainly Claude Code. I decide each change, read every commit and diff before I
push it, and merge every pull request myself. Dependabot pushes its own branches to
propose new versions of the CI actions, and I read those changes before I merge them. The
rules for changing the package are in [CONTRIBUTING.md](CONTRIBUTING.md).

## Security

Report a vulnerability privately, as described in [SECURITY.md](SECURITY.md).

## License

[Apache-2.0](LICENSE)
