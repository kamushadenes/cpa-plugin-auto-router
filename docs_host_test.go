package main

import (
	"os"
	"strings"
	"testing"
)

// The production proxy runs in the cliproxy LXC at 10.9.60.139. This check keeps the
// retired address out of the active operational files and requires the current one.
func TestActiveDocsProductionHost(t *testing.T) {
	const retired, current = "10.23.23.12", "10.9.60.139"
	for _, path := range []string{"Makefile", "README.md", "docs/runbook-production.md"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if strings.Contains(string(b), retired) {
			t.Errorf("%s references the retired production host %s", path, retired)
		}
		if !strings.Contains(string(b), current) {
			t.Errorf("%s does not reference the production host %s", path, current)
		}
	}
}
