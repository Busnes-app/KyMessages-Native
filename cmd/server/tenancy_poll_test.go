package main

import (
	"testing"
	"time"
)

// KyIdentity sends apps no org lifecycle webhook, so the org-list poll bounds how long a
// suspended org keeps its sessions; the other suite apps revoke within about a minute (fsn1 S6).
func TestTenancyPollBoundsSuspension(t *testing.T) {
	if tenancyPollEvery > 15*time.Second {
		t.Fatalf("tenancy poll every %s; a suspended org would keep its sessions that long", tenancyPollEvery)
	}
	if tenancyFullSyncTimeout < time.Minute {
		t.Fatalf("full read bounded by %s: a large org list could never finish", tenancyFullSyncTimeout)
	}
	// A start serves on a recent sync after tenancyStartupWait; the read itself gets longer.
	if tenancyStartupWait > time.Minute || tenancyStartupReadTimeout <= tenancyStartupWait {
		t.Fatalf("start waits %s for a read bounded by %s", tenancyStartupWait, tenancyStartupReadTimeout)
	}
}
