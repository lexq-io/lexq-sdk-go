package lexq

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func read(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// test runs testdata/readme/checkout_test.go on the code, in a module that uses this one, and
// returns what go test prints.
func test(t *testing.T, code string) (string, error) {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":           "module example\n\ngo 1.26.0\n\nrequire github.com/lexq-io/lexq-sdk-go v0.0.0\n\nreplace github.com/lexq-io/lexq-sdk-go => " + strconv.Quote(root) + "\n",
		"checkout.go":      code,
		"checkout_test.go": read(t, "testdata/readme/checkout_test.go"),
	} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command("go", "test", ".")
	command.Dir = folder
	output, err := command.CombinedOutput()
	return string(output), err
}

func TestTheExampleInTheREADME(t *testing.T) {
	blocks := regexp.MustCompile("(?s)```go\n(.*?)```").FindAllStringSubmatch(read(t, "README.md"), -1)
	if len(blocks) != 1 {
		t.Fatalf("README.md holds %d Go examples, want 1", len(blocks))
	}
	example := blocks[0][1]
	if output, err := test(t, example); err != nil {
		t.Errorf("the example gave %v\n%s", err, output)
	}
	for name, change := range map[string]struct{ from, to, problem string }{
		"without its fallback":                                  {`(?m)^.*func\(failed \*lexq\.Error\).*\n`, "", "in call to lexq.Execute"},
		"without asking whether the decision is there":          {`decision, ok := result\.Decision\(\)`, "decision := result.Decision()", "assignment mismatch"},
		"with a decision that is read before it is asked about": {`return result\.Value, false, nil`, `return result.Value, result.Decision().InputFacts["isBlocked"] == true, nil`, "result.Decision()"},
	} {
		t.Run(name, func(t *testing.T) {
			line := regexp.MustCompile(change.from)
			if len(line.FindAllString(example, -1)) != 1 {
				t.Fatalf("the example does not hold %s once", change.from)
			}
			output, err := test(t, line.ReplaceAllLiteralString(example, change.to))
			if err == nil || !strings.Contains(output, "[build failed]") || !strings.Contains(output, change.problem) {
				t.Errorf("the example gave %v\n%s", err, output)
			}
		})
	}
}

func TestTheREADMEInstallsThisVersion(t *testing.T) {
	text := read(t, "README.md")
	if want := "go get github.com/lexq-io/lexq-sdk-go@v" + version + "\n"; strings.Count(text, "go get ") != 1 || !strings.Contains(text, want) {
		t.Errorf("README.md does not hold %q as its one go get", want)
	}
}
