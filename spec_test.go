package lexq

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// contractVersion finds each word of CONTRACT.md with a version in it, such as v1.2.3 or v1.2.3-rc1.
var contractVersion = regexp.MustCompile(`[\w.-]*v[0-9]+\.[0-9]+\.[0-9]+[\w.-]*`)

// checkSpecification returns what is wrong with spec/ and with the version that CONTRACT.md names,
// or "" when nothing is.
func checkSpecification(root fs.FS) string {
	if folder, err := fs.Lstat(root, "spec"); err != nil || !folder.IsDir() {
		return "spec/ is not a directory"
	}
	entries, err := fs.ReadDir(root, "spec")
	if err != nil {
		return err.Error()
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
		if !entry.Type().IsRegular() {
			return "spec/" + entry.Name() + " is not a regular file"
		}
	}
	if !slices.Equal(names, []string{"SPEC.md", "spec.lock", "values.json"}) {
		return fmt.Sprintf("spec/ holds %v, want SPEC.md, spec.lock, and values.json", names)
	}
	var lock struct {
		Version string
		Files   map[string]struct{ SHA256 string }
	}
	content, err := fs.ReadFile(root, "spec/spec.lock")
	if err == nil {
		err = json.Unmarshal(content, &lock)
	}
	if err != nil {
		return "spec/spec.lock: " + err.Error()
	}
	for _, name := range []string{"SPEC.md", "values.json"} {
		content, err := fs.ReadFile(root, "spec/"+name)
		if err != nil {
			return err.Error()
		}
		if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != lock.Files[name].SHA256 {
			return "spec/" + name + " is not the copy that spec/spec.lock records"
		}
	}
	contract, err := fs.ReadFile(root, "CONTRACT.md")
	if err != nil {
		return err.Error()
	}
	var named []string
	for _, word := range contractVersion.FindAllString(string(contract), -1) {
		// The full stop of a sentence is no part of the version.
		named = append(named, strings.TrimSuffix(word, "."))
	}
	if !slices.Equal(named, []string{lock.Version}) {
		return fmt.Sprintf("CONTRACT.md names the versions %v, want %s once", named, lock.Version)
	}
	return ""
}

func TestTheSpecificationIsTheCopyThatCONTRACTNames(t *testing.T) {
	if problem := checkSpecification(os.DirFS(".")); problem != "" {
		t.Error(problem)
	}
}

func TestAChangedSpecificationFailsTheCheck(t *testing.T) {
	for problem, change := range map[string]func(fstest.MapFS){
		"spec/SPEC.md is not the copy that spec/spec.lock records":     func(root fstest.MapFS) { root["spec/SPEC.md"].Data[0] ^= 1 },
		"spec/values.json is not the copy that spec/spec.lock records": func(root fstest.MapFS) { root["spec/values.json"].Data[0] ^= 1 },
		"spec/SPEC.md is not a regular file":                           func(root fstest.MapFS) { root["spec/SPEC.md"].Mode = fs.ModeSymlink },
		"spec/ holds [SPEC.md notes.md spec.lock values.json]":         func(root fstest.MapFS) { root["spec/notes.md"] = &fstest.MapFile{} },
		"spec/ holds [SPEC.md spec.lock]":                              func(root fstest.MapFS) { delete(root, "spec/values.json") },
		"CONTRACT.md names the versions []":                            func(root fstest.MapFS) { root["CONTRACT.md"].Data = nil },
		"CONTRACT.md names the versions [v9.9.9]":                      func(root fstest.MapFS) { root["CONTRACT.md"].Data = []byte("follows v9.9.9.") },
		"CONTRACT.md names the versions [v0.2.0 v0.2.0]":               func(root fstest.MapFS) { root["CONTRACT.md"].Data = []byte("v0.2.0, v0.2.0") },
		"CONTRACT.md names the versions [v0.2.0-rc1]":                  func(root fstest.MapFS) { root["CONTRACT.md"].Data = []byte("follows v0.2.0-rc1.") },
		"CONTRACT.md names the versions [v0.2.0.1]":                    func(root fstest.MapFS) { root["CONTRACT.md"].Data = []byte("follows v0.2.0.1.") },
		"spec/ is not a directory":                                     func(root fstest.MapFS) { root["spec"] = &fstest.MapFile{Mode: fs.ModeSymlink} },
	} {
		root := fstest.MapFS{}
		for _, name := range []string{"spec/SPEC.md", "spec/spec.lock", "spec/values.json", "CONTRACT.md"} {
			content, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			root[name] = &fstest.MapFile{Data: content}
		}
		change(root)
		if got := checkSpecification(root); !strings.HasPrefix(got, problem) {
			t.Errorf("got %q, want %q", got, problem)
		}
	}
}

// values is what the tests read from spec/values.json.
type values struct {
	Constants struct {
		KeyLength   int `json:"IDEMPOTENCY_KEY_MAX_LENGTH"`
		RepeatHours int `json:"REPLAY_RETENTION_HOURS"`
	}
	// statuses holds the HTTP status of each error code.
	statuses map[string]string
}

func readValues(t *testing.T) values {
	t.Helper()
	var file struct {
		values
		ErrorCodes []struct {
			Code       string
			HTTPStatus int
		}
	}
	if err := json.Unmarshal([]byte(read(t, "spec/values.json")), &file); err != nil {
		t.Fatal(err)
	}
	file.statuses = map[string]string{}
	for _, each := range file.ErrorCodes {
		file.statuses[each.Code] = strconv.Itoa(each.HTTPStatus)
	}
	return file.values
}

func TestTheCodesAreInTheSpecification(t *testing.T) {
	statuses := readValues(t).statuses
	for _, code := range []string{codeKeyInUse, codeKeySpent, codeQuotaExceeded, codeActionFailed} {
		if statuses[code] == "" {
			t.Errorf("spec/values.json does not hold %s", code)
		}
	}
	if len(backoff) != maxAttempts-1 {
		t.Errorf("there are %d waits between %d attempts", len(backoff), maxAttempts)
	}
}

func TestTheDocumentationStatesTheValuesOfTheClient(t *testing.T) {
	values := readValues(t)
	seconds := func(d time.Duration) int64 { return int64(d / time.Second) }
	milliseconds := func(r waitRange) string {
		return fmt.Sprintf("%d to %d ms", r.shortest.Milliseconds(), r.longest.Milliseconds())
	}
	marks := regexp.MustCompile(`(?m)^\s*//`)
	text := map[string]string{}
	for _, name := range []string{"client.go", "execute.go", "errors.go", "README.md", "CONTRACT.md"} {
		text[name] = strings.Join(strings.Fields(marks.ReplaceAllString(read(t, name), "")), " ")
	}
	for _, statement := range []struct{ file, text string }{
		{"client.go", fmt.Sprintf("WithDeadline sets how long a call can take, %d seconds by default", seconds(defaultDeadline))},
		{"client.go", fmt.Sprintf("a call makes up to %d attempts", maxAttempts)},
		{"client.go", fmt.Sprintf("%s after the first attempt, %s after the second, and %s after the third", milliseconds(backoff[0]), milliseconds(backoff[1]), milliseconds(backoff[2]))},
		{"client.go", fmt.Sprintf("after I-002, %v to %v seconds", rateLimitWait.shortest.Seconds(), rateLimitWait.longest.Seconds())},
		{"client.go", fmt.Sprintf("after I-002, %v to %v seconds", keyInUseWait.shortest.Seconds(), keyInUseWait.longest.Seconds())},
		{"client.go", fmt.Sprintf("while retries are on, %d seconds by default", seconds(defaultAttemptTimeout))},
		{"client.go", "the URL that calls go to, " + defaultBaseURL + " by default"},
		{"client.go", fmt.Sprintf("open the circuit breaker, %d by default", defaultBreakerThreshold)},
		{"client.go", fmt.Sprintf("a trial call through, %d seconds by default", seconds(defaultBreakerCooldown))},
		{"client.go", fmt.Sprintf("LexQ takes up to %d of them, and answers a longer key with %s (I-003)", values.Constants.KeyLength, values.statuses["I-003"])},
		{"client.go", fmt.Sprintf("for %d hours after a decision, LexQ answers %s (I-001)", values.Constants.RepeatHours, values.statuses["I-001"])},
		{"execute.go", fmt.Sprintf("repeating the call within %d hours", values.Constants.RepeatHours)},
		{"errors.go", fmt.Sprintf(`the answer the call ended on, or "". It has at most %d characters`, maxErrorCodeLength)},
		{"errors.go", fmt.Sprintf("carries none, such as a %s with C-004. It has at most %d characters", values.statuses["C-004"], maxTraceIDLength)},
		{"errors.go", fmt.Sprintf("this key within %d hours", values.Constants.RepeatHours)},
		{"README.md", fmt.Sprintf("a %d-second deadline and %d seconds per attempt", seconds(defaultDeadline), seconds(defaultAttemptTimeout))},
		{"README.md", fmt.Sprintf("the limit of %d attempts", maxAttempts)},
		{"README.md", fmt.Sprintf("after %d counted calls in a row, calls go straight to the fallback for %d seconds", defaultBreakerThreshold, seconds(defaultBreakerCooldown))},
		{"README.md", fmt.Sprintf("each for at most %d seconds without use", seconds(unusedLimit))},
		{"CONTRACT.md", fmt.Sprintf("keeps up to %d connections open between calls, each for %d seconds without use", maxUnused, seconds(unusedLimit))},
		{"CONTRACT.md", fmt.Sprintf("The headers of an answer can take up to %d MiB", maxHeaderBytes>>20)},
		{"README.md", fmt.Sprintf("LexQ takes up to %d of them", values.Constants.KeyLength)},
		{"README.md", fmt.Sprintf("for %d hours after a decision", values.Constants.RepeatHours)},
		{"README.md", fmt.Sprintf("repeating the call within %d hours", values.Constants.RepeatHours)},
	} {
		if !strings.Contains(text[statement.file], statement.text) {
			t.Errorf("%s does not say %q", statement.file, statement.text)
		}
	}
	stated := regexp.MustCompile("`([0-9]{3})` (?:\\(|with )`([A-Z]+-[0-9]{3})`").FindAllStringSubmatch(text["README.md"], -1)
	if len(stated) == 0 {
		t.Error("README.md gives no error code a status, so this test checks none")
	}
	for _, each := range stated {
		if each[1] != values.statuses[each[2]] {
			t.Errorf("README.md gives %s the status %s, want %s", each[2], each[1], values.statuses[each[2]])
		}
	}
}

func TestTheDocumentationAndCINameTheOldestGoVersion(t *testing.T) {
	oldest := regexp.MustCompile(`(?m)^go ([0-9]+\.[0-9]+)\.0$`).FindStringSubmatch(read(t, "go.mod"))
	if oldest == nil {
		t.Fatal("go.mod does not name the first release of a Go version")
	}
	for file, statement := range map[string]string{
		"README.md":                "It needs Go " + oldest[1] + " or later",
		"CONTRACT.md":              "in Go " + oldest[1] + " a method cannot have one",
		".github/workflows/ci.yml": `go: ["` + oldest[1] + `", `,
	} {
		if !strings.Contains(read(t, file), statement) {
			t.Errorf("%s does not say %q", file, statement)
		}
	}
	if !strings.Contains(read(t, "README.md"), "The tests need Go "+oldest[1]+" or later") {
		t.Error("README.md does not name the version that the tests need")
	}
}
