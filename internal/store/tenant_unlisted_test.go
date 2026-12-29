package store_test

import (
	"context"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Only an active org that KyIdentity's list never named counts as never listed: one that was
// stopped here, or whose sign-outs are still due, is known, and its people never get a wait.
func TestTenantUnlisted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	unlisted := func(org string) bool {
		t.Helper()
		tenant, err := st.Chat().GetTenant(ctx, org)
		if err != nil {
			t.Fatal(err)
		}
		return tenant.Unlisted
	}
	setStatus := func(org, status string) {
		t.Helper()
		if err := st.Chat().SetTenantStatus(ctx, org, status); err != nil {
			t.Fatal(err)
		}
	}
	for _, org := range []string{"org-new", "org-listed"} {
		if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if !unlisted(org) {
			t.Fatalf("%s: an org the list never named is not unlisted", org)
		}
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: "org-listed", Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true,
	}); err != nil {
		t.Fatal(err)
	}
	if unlisted("org-listed") {
		t.Fatal("a listed org is unlisted")
	}
	setStatus("org-new", store.TenantStatusSuspended)
	if unlisted("org-new") {
		t.Fatal("a suspended org is unlisted")
	}
	if _, err := st.Chat().ApplyTenantLifecycle(ctx, "org-new", store.TenantStatusDeleted, 1); err != nil {
		t.Fatal(err)
	}
	setStatus("org-new", store.TenantStatusActive) // the sign-outs of the deletion are still due
	if unlisted("org-new") {
		t.Fatal("an org with sign-outs due is unlisted")
	}
}
