package main

import (
	"os"
	"strings"
	"testing"
)

// The weekly updater unit must publish the table to the current cliproxy LXC
// (10.9.60.139), never to the retired host (issue #45).
func TestUpdaterUnitPublishesToCurrentLXC(t *testing.T) {
	b, err := os.ReadFile("systemd/cpa-auto-router-update.service")
	if err != nil {
		t.Fatalf("read systemd/cpa-auto-router-update.service: %v", err)
	}
	unit := string(b)
	if strings.Contains(unit, "10.23.23.12") {
		t.Errorf("unit still targets the retired host 10.23.23.12:\n%s", unit)
	}
	var publish string
	for _, line := range strings.Split(unit, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "ExecStartPost=") {
			publish = strings.TrimSpace(line)
		}
	}
	if publish == "" {
		t.Fatal("no ExecStartPost publish line found in the unit")
	}
	// scp and ssh must both point at the current LXC.
	if got, want := strings.Count(publish, "root@10.9.60.139"), 2; got != want {
		t.Errorf("ExecStartPost mentions root@10.9.60.139 %d times, want %d:\n%s", got, want, publish)
	}
}
