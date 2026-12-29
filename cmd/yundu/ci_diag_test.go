package main

// Temporary CI diagnostic: job logs are not readable without repo admin
// rights, so on GitHub Actions re-exec the test binary verbosely and
// surface failing test names as workflow annotations. Remove once the
// CI-only failure is identified and fixed.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("NEP_CI_DIAG_CHILD") == "1" {
		os.Exit(m.Run())
	}
	cmd := exec.Command(os.Args[0], append(os.Args[1:], "-test.v=true")...)
	cmd.Env = append(os.Environ(), "NEP_CI_DIAG_CHILD=1")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := buf.String()
	fmt.Print(out)
	if err != nil {
		esc := func(s string) string {
			s = strings.ReplaceAll(s, "%", "%25")
			s = strings.ReplaceAll(s, "\r", "%0D")
			return strings.ReplaceAll(s, "\n", "%0A")
		}
		fails := regexp.MustCompile(`(?m)^\s*--- FAIL: (\S+)`).FindAllStringSubmatch(out, -1)
		for _, f := range fails {
			detail := ""
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "_test.go:") {
					detail += strings.TrimSpace(line) + " | "
				}
			}
			if len(detail) > 2000 {
				detail = detail[len(detail)-2000:]
			}
			fmt.Printf("::error title=go test failure::%s\n", esc(f[1]+" "+detail))
		}
		if idx := strings.Index(out, "WARNING: DATA RACE"); idx >= 0 {
			end := idx + 3000
			if end > len(out) {
				end = len(out)
			}
			fmt.Printf("::error title=data race::%s\n", esc(out[idx:end]))
		}
		if len(fails) == 0 {
			runs := regexp.MustCompile(`(?m)^=== RUN\s+(\S+)`).FindAllStringSubmatch(out, -1)
			last := "none"
			if len(runs) > 0 {
				last = runs[len(runs)-1][1]
			}
			tail := out
			if len(tail) > 3000 {
				tail = tail[len(tail)-3000:]
			}
			fmt.Printf("::error title=go test failure no FAIL line::last test %s tail %s\n", esc(last), esc(tail))
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		os.Exit(1)
	}
}
