package agent

import (
	"encoding/json"
	"testing"
)

func TestAcceptanceForegroundChecks(t *testing.T) {
	for _, tc := range []struct {
		command, output string
		pass            bool
	}{
		{"npx tsc --version", "Version 5.8.0", false},
		{"cargo test --no-run", "Finished test profile", false},
		{"cargo test", "running 0 tests\ntest result: ok. 0 passed", false},
		{"cargo test --workspace", "running 2 tests\n2 passed\nrunning 0 tests", true},
		{"go test ./...", "?   \ta\t[no test files]\n?   \tb\t[no test files]", false},
		{"go test ./a ./b", "?   \ta\t[no test files]\nok  \tb\t(cached)", true},
		{"go test -run Missing", "ok  pkg  0.02s [no tests to run]", false},
		{"go test -run Missing ./...", "ok\ta\t0.02s [no tests to run]\nok\tb\t(cached) [no tests to run]", false},
		{"go test -run TestOne ./...", "ok\ta\t0.02s [no tests to run]\nok\tb\t0.03s", true},
		{"python3 -m pytest --collect-only -q", "3 tests collected", false},
		{"pytest '--co'", "3 tests collected", false},
		{"python3 -m unittest -h", "usage: unittest", false},
		{"npm test -- --help", "usage", false},
		{"go test -list .", "TestExample\nok", false},
		{"go test -list=false", "ok", false},
		{"go test -test.list .", "TestExample\nok", false},
		{"go test --test.list .", "TestExample\nok", false},
		{"go test --test.list=false", "ok", false},
		{"go test -n ./...", "", false},
		{"go test -c", "", false},
		{"go test -n=true", "", false},
		{"go test -c=1", "", false},
		{"go test -n=invalid", "ok", false},
		{"go test -n=false ./...", "ok", true},
		{"go test -c=false", "ok", true},
		{"go test -n=0 -c=FALSE", "ok", true},
		{"go test -n=false -c", "", false},
		{"go test --n ./...", "", false},
		{"go test --c", "", false},
		{"go test --n=true", "", false},
		{"go test --c=1", "", false},
		{"go test --n=invalid", "ok", false},
		{"go test --n=false --c=0", "ok", true},
		{"go test --c=FALSE --n", "", false},
		{"npm test -- --dry-run=true", "ok", false},
		{"python3 -m unittest", "Ran 0 tests in 0.000s\n\nOK", false},
		{"python3 -m unittest -v", "Ran 10 tests in 0.012s\n\nOK", true},
		{"pytest -n 2", "2 passed", true},
		{"go test -run TestVersion ./...", "ok", true},
		{"npx tsc --noEmit", "", true},
	} {
		t.Run(tc.command, func(t *testing.T) {
			a := (&Engine{Verify: "code"}).newAcceptance("fix")
			args, err := json.Marshal(map[string]string{"command": tc.command})
			if err != nil {
				t.Fatal(err)
			}
			call := makeToolCall("check", "shell", string(args))
			a.observe(call, classify(call), toolCallOutcome{}, tc.output)
			if a.checked != tc.pass || (a.verdict() == "PASS") != tc.pass {
				t.Fatal(a.checklist())
			}
		})
	}
}

func TestAcceptanceRunnerQueryIsNotEvidence(t *testing.T) {
	a := (&Engine{Verify: "e2e"}).newAcceptance("verify")
	call := makeToolCall("query", "shell", `{"command":"npx playwright test --list"}`)
	a.observe(call, classify(call), toolCallOutcome{}, "1 passed")
	if a.checked || a.e2e || a.verdict() == "PASS" {
		t.Fatal(a.checklist())
	}
}
