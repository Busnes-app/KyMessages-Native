package sso

import (
	"testing"

	"github.com/Busnes-app/ky-primitives/suitedir"
)

func TestListedExport(t *testing.T) {
	for status, want := range map[string]struct{ without, with bool }{ // KyIdentity's `export` field
		suitedir.OrgActive:            {false, false},
		suitedir.OrgSuspended:         {false, true},
		suitedir.OrgDeletionScheduled: {true, true},
		suitedir.OrgDeleted:           {false, false},
		"paused":                      {false, false}, // a status this version does not know
	} {
		if got := listedExport(suitedir.Org{Status: status, Enabled: true}); got != want.without {
			t.Errorf("%s: %v, want %v", status, got, want.without)
		}
		if got := listedExport(suitedir.Org{Status: status, Enabled: true, Export: true}); got != want.with {
			t.Errorf("%s with export: %v, want %v", status, got, want.with)
		}
		if listedExport(suitedir.Org{Status: status, Export: true}) {
			t.Errorf("%s with this app off: may export", status)
		}
	}
}
