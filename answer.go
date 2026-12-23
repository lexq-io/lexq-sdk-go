package lexq

import (
	"fmt"
	"strings"
)

// read returns the decision that the answer carries, or the error of an answer that is not a
// decision. The error lacks only the attempts and the idempotency key.
func (a *answer) read() (*Decision, *Error) {
	body, problem := a.readBody()
	if problem == "" {
		var decision *Decision
		if decision, problem = a.readResult(body); decision != nil {
			return decision, nil
		}
	}
	if a.status >= 300 && a.status < 400 {
		problem = ", a redirect, which the client does not follow"
	}

	failed := &Error{Reason: ReasonResponse, Status: a.status, message: fmt.Sprintf("LexQ answered %d", a.status)}
	if code, _ := body["errorCode"].(string); isToken(code, maxErrorCodeLength) {
		failed.ErrorCode = code
		failed.message += " " + code
	}
	failed.message += problem
	message, _ := body["message"].(string)
	if message = oneLine(message, maxMessageLength); message != "" {
		failed.message += ": " + message
	}
	// Only an answer that reports a failure carries the trace ID of a failed execution.
	if data, _ := body["data"].(map[string]any); body["result"] == "ERROR" {
		if traceID, _ := data["traceId"].(string); isToken(traceID, maxTraceIDLength) {
			failed.TraceID = traceID
		}
	}
	return nil, failed
}

// readBody returns the JSON object in the body, or what keeps the client from reading one.
func (a *answer) readBody() (map[string]any, string) {
	if a.tooLarge {
		return nil, fmt.Sprintf(" with a body larger than %d bytes", maxResponseBytes)
	}
	value, err := readJSON(a.body)
	if err != nil {
		return nil, " " + err.Error()
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, " with JSON that is not an object"
	}
	return object, ""
}

// readResult returns the decision in the body. Without one, it returns what is wrong with the
// answer, or "" when the status alone says that the call failed.
func (a *answer) readResult(body map[string]any) (*Decision, string) {
	succeeded := a.status >= 200 && a.status < 300
	if body["result"] != "SUCCESS" {
		if succeeded {
			return nil, " without result SUCCESS"
		}
		return nil, ""
	}
	if !succeeded {
		return nil, " with result SUCCESS, which only a 2xx status can carry"
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		return nil, " with result SUCCESS but no data"
	}
	decision, problem := readDecision(data)
	if decision == nil {
		return nil, " with result SUCCESS but a decision " + problem
	}
	return decision, ""
}

// isToken reports whether text is 1 to longest ASCII letters, digits, hyphens, or underscores,
// the form of the error codes and the trace IDs that an error keeps.
func isToken(text string, longest int) bool {
	return text != "" && len(text) <= longest && !strings.ContainsFunc(text, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	})
}
