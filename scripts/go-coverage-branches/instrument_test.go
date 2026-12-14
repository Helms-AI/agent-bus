package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fixture = `package main

import "fmt"

func invoke(stop bool) {
	signal := make(chan bool, 1)
	if stop {
		signal <- true
	}
	rounds:
	for _, value := range []int{12, 99} {
		switch value {
		case 12:
			if stop && value > 0 && value < 100 {
				break rounds
			}
		}
	}
	select {
	case <-signal:
	default:
	}
	for i := 0; i < 1; i++ {
		fmt.Println("loop body")
	}
}

func main() {
	invoke(true)
	invoke(false)
}
`

const fixtureProbe = `package probe

import "fmt"

func Hit(id string) { fmt.Println(id) }
func Decision[T ~bool](id string, value T) T {
	if value {
		Hit(id+":true")
	} else {
		Hit(id+":false")
	}
	return value
}
`

func TestInstrumentedFixturePreservesRangeExitAndShortCircuitSemantics(t *testing.T) {
	dir := t.TempDir()
	main, expected, err := instrumentSource("main.go", "fixture.invalid/coverage/probe", []byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "probe"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"main.go":        main,
		"go.mod":         []byte("module fixture.invalid/coverage\n\ngo 1.22.0\n"),
		"probe/probe.go": []byte(fixtureProbe),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := exec.Command("go", "run", ".")
	run.Dir = dir
	run.Env = append(os.Environ(), "GOFLAGS=")
	result, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("instrumented program did not run: %v\n%s\n%s", err, result, main)
	}
	events := strings.TrimSpace(strings.ReplaceAll(string(result), "loop body\n", ""))
	totals, err := reportBranches(expected, strings.NewReader(events))
	if err != nil {
		t.Fatal(err)
	}
	if totals != (branchCounts{Covered: 16, Total: 16}) {
		t.Fatalf("unexpected branch coverage: %+v\n%s", totals, events)
	}
	if strings.Count(events, ":range-end") != 1 {
		t.Fatalf("a labeled break was counted as a normal range exit: %s", events)
	}
}

func TestBranchReportRequiresADeclaredOutcome(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		expected []string
		hits     string
	}{
		{name: "missing outcomes"},
		{name: "repeated outcome", expected: []string{"a", "a"}},
		{name: "stray observation", expected: []string{"a"}, hits: "b\n"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if _, err := reportBranches(scenario.expected, strings.NewReader(scenario.hits)); err == nil {
				t.Fatal("invalid data was accepted")
			}
		})
	}
}
