//go:build !kyhosted

package main

import "testing"

// Outside the hosted build every subcommand stays available.
func TestHostedCommands(t *testing.T) {
	for _, cmd := range []string{"apply-setup", "init-admin", "restore", "unknown"} {
		if err := checkHostedCommand([]string{cmd}); err != nil {
			t.Errorf("%q: %v", cmd, err)
		}
	}
}
