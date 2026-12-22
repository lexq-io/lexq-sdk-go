package lexq

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
)

// Source says whether a [Result] holds LexQ's decision or the fallback's value.
type Source string

// The two sources of a result.
const (
	SourceLexQ     Source = "lexq"
	SourceFallback Source = "fallback"
)

// Result is what [Execute] returns: LexQ's decision, which the method Decision returns, or the
// value the fallback returned with the error that sent the call to it.
//
// For a Result, log/slog and the verbs %v and %s of fmt write only its source with the trace ID or
// the reason. encoding/json leaves the decision out, so to store one, encode its Data.
type Result[T any] struct {
	Source Source
	// Value is what the fallback returned when Source is [SourceFallback], and the zero value of
	// T otherwise.
	Value T
	// Err is why the fallback ran when Source is [SourceFallback], and nil otherwise. It holds the
	// [*Error] that the fallback received, and errors.AsType[*lexq.Error] returns it from there.
	Err error

	decision *Decision
}

// Decision returns LexQ's decision and true, or nil and false when the fallback ran.
func (r Result[T]) Decision() (*Decision, bool) { return r.decision, r.decision != nil }

// String returns the source of the result with the decision's trace ID or the error's reason.
func (r Result[T]) String() string {
	if r.decision != nil {
		return fmt.Sprintf("lexq.Result(%s, traceId=%q)", r.Source, r.decision.TraceID)
	}
	if failed, ok := errors.AsType[*Error](r.Err); ok {
		return fmt.Sprintf("lexq.Result(%s, reason=%s)", r.Source, failed.Reason)
	}
	return fmt.Sprintf("lexq.Result(%s)", r.Source)
}

// GoString returns what String returns, so that %#v shows no fact either.
func (r Result[T]) GoString() string { return r.String() }

// LogValue returns what String returns, so that log/slog writes no fact.
func (r Result[T]) LogValue() slog.Value { return slog.StringValue(r.String()) }

// Decision is LexQ's decision.
//
// A JSON object in it is a map[string]any, a JSON list a []any, and a number a [json.Number]
// that holds the text LexQ wrote. To compare two numbers by value, read each into a [math/big.Rat]:
// the operators ==, <, and + work on the text. The fields hold what the Execution API reference
// shows, and Data holds every field LexQ sent, including any that LexQ added later. The field for a
// layer, the contexts, or a trace list is empty when LexQ left it out or sent null. An answer
// without a traceId, an executedAt, or a totalProcessingTimeMs is not a decision.
//
// For a Decision, log/slog and the verbs %v and %s of fmt write only the trace ID. For another
// value that holds one, such as a slice or a struct, they can write its fields, facts included.
type Decision struct {
	// TraceID is the execution's audit handle. Store it with the record the decision applies to. A
	// repeat that LexQ answered from the idempotency key has the TraceID and the ExecutedAt of the
	// first call.
	TraceID string
	// ExecutedAt is when LexQ made the decision, as LexQ wrote it.
	ExecutedAt string
	// TotalProcessingTimeMs is how long LexQ took, in milliseconds.
	TotalProcessingTimeMs int64
	// InputFacts holds the facts as LexQ received them.
	InputFacts map[string]any
	// InputContexts holds the contexts as LexQ received them.
	InputContexts map[string]any
	// MutatedFacts holds the new value of each fact the request sent that a rule changed.
	MutatedFacts map[string]any
	// GeneratedVariables holds the keys the request did not send, such as a SET_FACT target, and
	// keys that only describe the decision, such as paymentAmount__delta. A BLOCK action writes
	// isBlocked: true and blockReason, and they are here when the request did not send them. A
	// request that sent isBlocked finds it in MutatedFacts, or only in InputFacts when it sent true.
	GeneratedVariables map[string]any
	// ExecutionTraces lists the rules LexQ evaluated. Each entry holds policyGroupId,
	// policyVersionId, ruleId, ruleName, matched, matchExpression, and generatedActions, which lists
	// the type and the parameters of each action of the rule, whether or not it ran.
	ExecutionTraces []map[string]any
	// DecisionTraces says why each rule LexQ evaluated fired or did not. Each entry holds ruleId,
	// ruleName, policyGroupId, policyVersionId, status, reasonCode, and reasonDetail. The status is
	// SELECTED when the rule's actions ran, and
	// https://docs.lexq.io/guides/policy-rules#decision-trace lists the others.
	DecisionTraces []map[string]any
	// Data holds every field of LexQ's data under the name LexQ gives it.
	// Data["totalProcessingTimeMs"] is an int64, and every other number a [json.Number]. The other
	// fields share its maps, so a change to one shows in the other.
	Data map[string]any
}

// String returns the trace ID alone, because the rest of a decision holds the facts, which a log
// should not.
func (d Decision) String() string { return fmt.Sprintf("lexq.Decision(traceId=%q)", d.TraceID) }

// GoString returns what String returns, so that %#v shows no fact either.
func (d Decision) GoString() string { return d.String() }

// LogValue returns what String returns, so that log/slog writes no fact.
func (d Decision) LogValue() slog.Value { return slog.StringValue(d.String()) }

// readDecision returns the decision that the data of a 2xx answer with result SUCCESS holds, or
// what is wrong with the data, in words that never quote it. The decision keeps the map.
func readDecision(data map[string]any) (*Decision, string) {
	d := &Decision{Data: data}
	var ok bool
	if d.TraceID, ok = data["traceId"].(string); !ok || d.TraceID == "" {
		return nil, "without a traceId"
	}
	if d.ExecutedAt, ok = data["executedAt"].(string); !ok || d.ExecutedAt == "" {
		return nil, "without executedAt"
	}
	milliseconds, ok := data["totalProcessingTimeMs"].(json.Number)
	if !ok {
		return nil, "whose totalProcessingTimeMs is not a number"
	}
	if d.TotalProcessingTimeMs, ok = wholeNumber(string(milliseconds)); !ok {
		return nil, "whose totalProcessingTimeMs is not a whole number that an int64 holds"
	}
	d.Data["totalProcessingTimeMs"] = d.TotalProcessingTimeMs
	for _, layer := range []struct {
		name string
		into *map[string]any
	}{
		{"inputFacts", &d.InputFacts},
		{"inputContexts", &d.InputContexts},
		{"mutatedFacts", &d.MutatedFacts},
		{"generatedVariables", &d.GeneratedVariables},
	} {
		if data[layer.name] == nil {
			*layer.into = map[string]any{}
		} else if *layer.into, ok = data[layer.name].(map[string]any); !ok {
			return nil, "whose " + layer.name + " is not an object"
		}
	}
	for _, traces := range []struct {
		name string
		into *[]map[string]any
	}{
		{"executionTraces", &d.ExecutionTraces},
		{"decisionTraces", &d.DecisionTraces},
	} {
		list, ok := data[traces.name].([]any)
		if !ok && data[traces.name] != nil {
			return nil, "whose " + traces.name + " is not a list of objects"
		}
		*traces.into = make([]map[string]any, len(list))
		for index, each := range list {
			if (*traces.into)[index], ok = each.(map[string]any); !ok {
				return nil, "whose " + traces.name + " is not a list of objects"
			}
		}
	}
	return d, ""
}
