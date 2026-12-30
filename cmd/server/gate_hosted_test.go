//go:build kyhosted

package main

import (
	"strings"
	"testing"
)

// A hosted build runs the server and hostedCommands; every other subcommand would open,
// create or set up a single-tenant install.
func TestHostedCommands(t *testing.T) {
	for _, args := range [][]string{nil, {"invalidate-grants"}, {"resume-storage-reports"}, {"adopt-attachments"}, {"call-server"}, {"version"}, {"healthcheck"}, {"blocked-calls"}} {
		if err := checkHostedCommand(args); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, cmd := range []string{"apply-setup", "init-admin", "backup-drill", "export-capsule", "deposit",
		"restore", "restore-attachments", "unknown", ""} {
		if err := checkHostedCommand([]string{cmd}); err == nil || !strings.Contains(err.Error(), "this is a hosted build") {
			t.Errorf("%q: err = %v, want the hosted refusal", cmd, err)
		}
	}
}
