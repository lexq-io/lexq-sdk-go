# Client contract

The Go client follows v0.3.0 of the LexQ SDK specification. The specification's version
numbers are separate from the client's. [spec/SPEC.md](spec/SPEC.md) is an unchanged copy
of that version and says what the client must do when it calls LexQ. This file lists where
the client does not yet do what that version says, and it maps the specification onto Go.

## Not followed yet

Until an item is closed, the client does what the item says instead.

- **Where the client starts** ([Sending a request](spec/SPEC.md#sending-a-request)): the
  client tells where it runs by `runtime.GOOS` alone. A program built for `GOOS=js` runs in
  a web page or in Node.js, and the client refuses to start in both, though Node.js can be a
  server. It could not reach LexQ there: with `GOOS=js`, Go's `net` package, through which the
  client connects, has no network.
- **Answers that nobody asked for, outside Unix** ([Connections](spec/SPEC.md#connections)): on a
  system other than Unix, such as Windows, the client can fail to notice an answer that arrives on
  an unused connection just before the next request goes out on it.
- **Early answers** ([Connections](spec/SPEC.md#connections)): LexQ can answer before it has the
  whole request and then close the connection. An operating system can drop such an answer before
  the client reads it, and the attempt then fails as `connection`. In the client's tests, Linux and
  macOS never do that.

## Language mapping

| What the specification leaves to each SDK | The Go client |
|---|---|
| The shape of a call | `Execute` blocks until it has LexQ's decision or the fallback's value. It is a function that takes the client, not a method of the client: the type of the fallback's value is a type parameter, and in Go 1.26 a method cannot have one. It returns a `Result`. Its `Decision` method returns LexQ's decision and `true`, or `false` when the fallback ran, and then `Value` holds the fallback's value and `Err` the error. Code that reads the decision without taking that second value does not compile. The fallback runs on the goroutine that called `Execute`. If the fallback returns an error, so does `Execute`. The fallback is a parameter, so a call without one does not compile. A test compiles both kinds of code and fails if the compiler accepts either. |
| The error type, and how a programming error is reported | The fallback receives a `*Error`, and `Err` holds it as an `error`. If the type of `Err` were `*Error`, a caller's function that returns `Err` as an `error` would return one that is not nil even after a decision. A programming error makes `NewClient` or `Execute` return an error that wraps `ErrInvalidArgument`, before anything is sent: a nil context, client, fallback, or option, a deadline, timeout, cool-down, or threshold that is not positive, an API key or a base URL the client cannot use, or a group ID that the specification rules out. Where the client refuses to start, `NewClient` returns an error that wraps `errors.ErrUnsupported`. |
| How it writes the reasons and the two values of `source` | As constants of the string types `Reason` and `Source`, with the text the specification uses: `ReasonBreakerOpen` is `"breaker_open"`, and the others are `ReasonInvalidInput`, `ReasonDeadline`, `ReasonTimeout`, `ReasonConnection`, and `ReasonResponse`. `SourceLexQ` is `"lexq"`, and `SourceFallback` is `"fallback"`. When a version of the specification adds a reason, the client adds a constant. A `switch` that has no `default` still compiles and ignores the new reason, so [CONTRIBUTING.md](CONTRIBUTING.md) counts that as a breaking change. |
| The exact decimal type, and how to compare two numbers by value | `json.Number`, which holds the text LexQ wrote, so `1.50` stays `1.50`. Go's standard library has no decimal type. To compare two numbers by value, or to calculate with them, read each into a `big.Rat` with `SetString`, and use `Cmp`. A `json.Number` is a string to Go, so `==`, `<`, and `+` compile and work on the text: `20` and `20.0` differ, and `9000` comes after `10000`. `TotalProcessingTimeMs` is an `int64`. |
| The text it writes for a number that carries no text of its own | A `float64` or a `float32` goes out as `encoding/json` writes it, so `0.1` goes out as `0.1`, `150000.0` as `150000`, `0.000001` as `0.000001`, `0.0000001` as `1e-7`, `1e20` as `100000000000000000000`, `1e21` as `1e+21`, and negative zero as `-0`. An integer or a `big.Int` goes out as its decimal digits. |
| The cancellation mechanism | The call's `context.Context`. When it is canceled, the client stops the attempt in flight and `Execute` returns `ctx.Err()`, without the fallback. A context whose deadline passes does not cancel the call, because the caller still wants a value: the call then ends with the fallback and the reason `deadline`, as it does at its own deadline. A decision that arrived before the cancellation is returned. |
| Where it refuses to start | `NewClient` fails where `runtime.GOOS` is `js`, as in a web page, and where it is `android` or `ios`. A desktop app looks like a server to the client, so the client starts there, and the documentation says to keep the client out of desktop apps. |
| How a field LexQ adds later reaches the caller | `Decision.Data` keeps every field of LexQ's `data` in a map, nested objects and lists included, so a field LexQ adds, even one inside a trace, reaches the caller before the client names it. When a later release adds such a field to `Decision`, it holds the zero value where LexQ leaves it out or sends `null`. A trace is a map, so any value of a LexQ enum, `null` included, arrives in it. |
| Which collections it refuses because it cannot rely on their order | None. Go has no set type, and a slice or an array has an order. A map goes out as a JSON object, whose key order LexQ ignores. A slice that the caller makes from the keys of a map is in no fixed order. The client cannot tell, so the documentation says to sort it. An iterator, such as the one `slices.Values` returns, is a function, and the client refuses every function. |
| Which key names could change how its own objects behave or which types its parser creates, and how it keeps them ordinary keys | None. The client reads each JSON object into a `map[string]any` and never into a struct, so a key only ever names an entry of a map. |
| How one client is shared across concurrent calls | A service creates one client and shares it. The client is safe to use from many goroutines at once, and those calls share its breaker and the connections it keeps open between calls. |
| The version of HTTP it uses with LexQ, and how it follows [Connections](spec/SPEC.md#connections) | HTTP/1.1 only. See **HTTP** under [Rules only Go has](#rules-only-go-has). |
| Any rule that only its language has | See [Rules only Go has](#rules-only-go-has). |

## Rules only Go has

**Values.** The facts and contexts can hold strings, bools, integers, `float64` and
`float32` values, `json.Number` and `big.Int` values, nil, maps whose keys are strings,
slices, arrays, and pointers to these. A type defined from one of them, such as
`type Tier string`, goes out as the type it is defined from, unless it has a `MarshalJSON` or
`MarshalText` method or is defined from `json.Number` or `big.Int`. One defined from
`json.Number` goes out as a string, as `encoding/json` writes it, because only `json.Number`
itself says that its text is a number. One defined from `big.Int` is a struct, which the client
refuses.

- A nil pointer goes out as `null`, a nil slice as `[]`, and a nil map as `{}`.
  `encoding/json` writes a nil slice and a nil map as `null`, but no condition matches a
  `null` value.
- A `json.Number` goes out as the text it holds. One whose text is not a JSON number, such
  as `json.Number("")`, fails the call as `invalid_input`.
- Any other value fails the call as `invalid_input`: a struct, a `[]byte` or an array of
  bytes, a `big.Float`, a `big.Rat`, a function, a channel, a complex number, a `uintptr`,
  and any type with a `MarshalJSON` or `MarshalText` method, such as `time.Time`. The client
  never runs such a method. NaN, an infinity, and a value that contains itself fail the call in
  the same way.
- The keys of a map go out sorted, so that the order in which Go lists them does not change
  the bytes.

**Surrogates.** UTF-8, the encoding of Go strings, has no form for an unpaired surrogate.
The client reads the escape `\ud800` in a response as the three bytes `"\xed\xa0\x80"`, and
writes those bytes as the same escape. In the facts and contexts, other bytes that are not
UTF-8 fail the call as `invalid_input`, and so does a high surrogate followed by a low one,
each as three bytes, because LexQ reads their two escapes as one character. A group ID that
is not UTF-8 is a programming error. `encoding/json` puts U+FFFD in place of an unpaired
surrogate and of bytes that are not UTF-8, so the client reads and writes JSON with its own
code.

**HTTP.** The client opens and keeps its connections itself, without an `http.Transport`. An
`http.Transport` can lose an answer that LexQ sends before it has the whole request, take an
answer that no request asked for as the answer to the next one, and write such an answer to the
standard logger. It also sends a request that has an `Idempotency-Key` again by itself when a
kept connection fails, which would be an attempt that the client does not count.

- The client follows no redirect.
- The client uses HTTP/1.1 only. Over HTTP/2, many calls would share one connection, and all
  of them would wait when a network device drops it.
- When the connection that carries a request breaks, brings a `101`, or brings no whole answer in
  time, or when the answer is a `502` or `504` without `I-002`, each later attempt of the call
  opens a new connection. One that was open before can be broken too, and the call has no second
  retry for that. When the connection that failed was one the client had kept, no later attempt of
  any call uses another that was open when the failed attempt began and has had no answer since.
  After a canceled attempt, later attempts can still use the other connections.
- The client reads an answer that comes before the whole request is out, even when LexQ then
  closes the connection, except as [Not followed yet](#not-followed-yet) says.
- Once any part of an answer arrives on a connection that no attempt is using, the client does
  not use that connection again, except as [Not followed yet](#not-followed-yet) says. Over
  HTTP/1.1, an answer does not say which request it is for, so the client cannot recognize an
  answer that nobody asked for once the next request is on its way.
- When an attempt ends without its whole answer, the client closes the TCP connection under TLS.
  Closing the TLS session would write to it first. While LexQ reads nothing, that write can
  wait, and the call with it, past the deadline.
- The client keeps up to 64 connections open between calls, each for 30 seconds without use, or
  for half the time that a `Keep-Alive` header in an answer gives, if that is shorter.
- A connection that is not open yet when its attempt ends has one more second to open. A later
  attempt can then use it.
- The headers of an answer can take up to 1 MiB. Larger ones end the attempt as `connection`.
- An `httptrace.ClientTrace` in the context of a call sees nothing of the request, because
  one of its hooks receives every header, the API key included.
- The client connects through the proxy that the environment variable `HTTPS_PROXY` names, as
  `http.ProxyFromEnvironment` decides. The proxy's URL must have the scheme `http` or `https`:
  with another, such as `socks5`, every attempt ends as `connection`. The client uses no proxy
  for a plain `http` base URL, because the proxy could read the API key.

**Text.** In a key path in an error message, the client also escapes each code point that
the Unicode tables of the Go version leave unassigned (`Cn`), because a later version of
Unicode can make it a format character. In LexQ's message, a run of them becomes one space.
For a `Decision`, `log/slog` and the verbs `%v` and `%s` of `fmt` write only the trace ID, and
for a `Result` its source with the trace ID or the reason. For another value that holds a
`Decision`, such as a slice or a struct, they can write its fields, facts included.
