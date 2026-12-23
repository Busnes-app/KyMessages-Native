package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// An export-only session passes only while its org is open for export, whichever way the org was
// looked up; without that it ended if the org serves, and waits if it does not.
func TestExportOnlySessionNeedsTheExportOpen(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for name, tc := range map[string]struct {
		org     string
		check   func(context.Context, string) (bool, error)
		checks  *store.RequestChecks
		want    error
		wantAny bool
	}{
		"open":                       {org: "o", checks: &store.RequestChecks{OrgServing: &no, OrgExportOpen: true}},
		"open and serving":           {org: "o", checks: &store.RequestChecks{OrgServing: &yes, OrgExportOpen: true}},
		"serving":                    {org: "o", checks: &store.RequestChecks{OrgServing: &yes}, want: store.ErrSessionExpired},
		"neither":                    {org: "o", checks: &store.RequestChecks{OrgServing: &no}, want: ErrOrgInactive},
		"looked up apart: serving":   {org: "o", want: store.ErrSessionExpired},
		"looked up apart: not":       {org: "o", check: func(context.Context, string) (bool, error) { return false, nil }, want: ErrOrgInactive},
		"looked up apart: no answer": {org: "o", check: func(context.Context, string) (bool, error) { return false, errors.New("db") }, wantAny: true},
		"no org":                     {want: store.ErrSessionExpired},
	} {
		check := tc.check
		if check == nil {
			check = func(context.Context, string) (bool, error) { return true, nil }
		}
		sm := &SessionManager{orgActive: check}
		err := sm.orgRefusalWith(context.Background(), &store.User{OrgID: tc.org}, true, tc.checks)
		if tc.wantAny {
			if err == nil || SignedOut(err) || errors.Is(err, ErrOrgInactive) {
				t.Errorf("%s: %v, want the lookup's error", name, err)
			}
		} else if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if err := (&SessionManager{}).orgRefusalWith(context.Background(), &store.User{}, true, nil); !errors.Is(err, store.ErrSessionExpired) {
		t.Errorf("single mode: %v, want ErrSessionExpired", err)
	}
}
