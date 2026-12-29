package sso

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Tenancy sync (multi mode, spec §7.4). KyIdentity's org list and erased list are the authority:
// a restore rewinds this database but not them. The leased sync job reads both incrementally
// every few minutes, from the revisions stored here (so a restore replays what it undid), and
// in full from zero once a day and at every start. Only an explicit deletion purges anything.

const (
	settingOrgsRevision       = "tenancy.orgs_revision"
	settingErasedRevision     = "tenancy.erased_revision"
	settingFullOrgsRevision   = "tenancy.full_orgs_revision"
	settingFullErasedRevision = "tenancy.full_erased_revision"
	syncFreshnessEvery        = time.Minute
	// SettingSyncedAt is the Unix second of the last complete sync, incremental or full.
	SettingSyncedAt = "tenancy.kyidentity_synced_at"
	// SettingFullSyncAt is the Unix second of the last full read that enforced missing orgs.
	SettingFullSyncAt = "tenancy.full_sync_at"
	// StartupSyncMaxAge is how old the last sync may be for a replica to serve while KyIdentity
	// cannot be reached at its start, and while it serves.
	StartupSyncMaxAge = 24 * time.Hour
	// SyncAgeTolerance is how far a recorded sync time may lie ahead of the database clock's
	// now (sub-second rounding of the whole-second stamp). Further ahead it is not trusted.
	SyncAgeTolerance = time.Second
)

// SyncAgeFresh reports whether a sync recorded age ago, measured on the database clock that
// stamped it (store.TenancySettingAge), is fresh: younger than StartupSyncMaxAge and not ahead
// of that clock beyond SyncAgeTolerance. No replica's wall clock enters the decision.
func SyncAgeFresh(age time.Duration) bool {
	return age >= -SyncAgeTolerance && age < StartupSyncMaxAge
}

// listedStatus maps KyIdentity's org status to the tenant status this app enforces.
func listedStatus(s string) string {
	switch s {
	case suitedir.OrgActive:
		return store.TenantStatusActive
	case suitedir.OrgDeleted:
		return store.TenantStatusDeleted
	default: // suspended, deletion_scheduled: stop serving, keep the data
		return store.TenantStatusSuspended
	}
}

// listedExport reports whether KyIdentity lets the org's members sign in to export while they may
// not sign in otherwise, from every app the org still has: while it is closing, and while it is
// suspended when KyIdentity says so (`export`). An app that is off for the org stays closed.
func listedExport(o suitedir.Org) bool {
	return o.Enabled && (o.Status == suitedir.OrgDeletionScheduled || o.Status == suitedir.OrgSuspended && bool(o.Export))
}

// AfterListError is a sync that failed after it had read the whole org list: what the list says is
// known then, though not all of it is applied.
type AfterListError struct {
	Err  error
	open []string
}

func (e *AfterListError) Error() string { return e.Err.Error() }
func (e *AfterListError) Unwrap() error { return e.Err }

// Opens reports whether the list lets this server serve the org, so that it only waits to be applied.
func (e *AfterListError) Opens(orgID string) bool { return slices.Contains(e.open, orgID) }

// afterList is err as an AfterListError for the orgs of the list it came after.
func (k *KyIdentityClient) afterList(err error, orgs []suitedir.Org) error {
	e := &AfterListError{Err: err}
	for _, o := range orgs {
		here := len(k.tenancy.Cells) == 0 || slices.Contains(k.tenancy.Cells, o.HomeRegion) || o.ID == k.tenancy.StaffOrgID
		if _, qerr := parseTenantQuotas(o.Quotas); here && qerr == nil && o.Enabled && o.Status == suitedir.OrgActive {
			e.open = append(e.open, o.ID)
		}
	}
	return e
}

// SyncTenancy reads both lists and applies them. full reads from zero and holds offline any
// active org a complete read does not list (within the guard); startup never holds one offline.
// An org whose sessions cannot be ended does not fail the sync: see sweepPending.
// A failure after the org list was read is an AfterListError.
func (k *KyIdentityClient) SyncTenancy(ctx context.Context, full, startup bool) error {
	if !k.tenancy.IsMultiTenant() {
		return nil
	}
	settings, pending, err := k.store.Chat().TenancySyncState(ctx)
	if err != nil {
		return err
	}
	// At most half of the time, so the lists are read whatever happens here.
	sctx, cancel := halfOf(ctx)
	k.sweepPending(sctx, k.rotated(pending))
	cancel()
	if err := k.syncLists(ctx, settings, full, startup); err != nil {
		return err
	}
	// The orgs these lists took offline. One that failed above waits for the next sync.
	queued, err := k.store.Chat().PendingTenantRevocations(ctx)
	if err != nil {
		return k.afterList(err, nil) // all of it is applied
	}
	k.sweepPending(ctx, slices.DeleteFunc(queued, func(id string) bool { return slices.Contains(pending, id) }))
	return nil
}

// syncLists applies both lists and records the sync.
func (k *KyIdentityClient) syncLists(ctx context.Context, settings map[string]string, full, startup bool) (err error) {
	dir, err := k.SuiteDirectory()
	if err != nil {
		return err
	}
	if dir == nil {
		return ErrSuiteOff
	}
	orgKey, erasedKey := settingOrgsRevision, settingErasedRevision
	if full {
		orgKey, erasedKey = settingFullOrgsRevision, settingFullErasedRevision
	}
	if startup {
		// A startup read can overlap the leased daily reconciliation; it cannot consume or change its progress.
		orgKey, erasedKey = "", ""
	}
	orgSince, erasedSince := revision(settings[orgKey]), revision(settings[erasedKey])
	if !full && !startup {
		// A partial daily pass has already applied this prefix; a 10-second tick can build on it.
		orgSince = max(orgSince, revision(settings[settingFullOrgsRevision]))
		erasedSince = max(erasedSince, revision(settings[settingFullErasedRevision]))
	}
	// Erasure is authoritative before any listing can admit restored accounts or orgs.
	erased, err := k.syncErased(ctx, erasedSince, erasedKey)
	if err != nil {
		return err
	}
	listSince := orgSince
	if full {
		listSince = 0 // A checkpoint skips writes, never membership checks against the current full list.
	}
	orgs, next, err := readListedOrgs(ctx, dir, listSince)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = k.afterList(err, orgs)
		}
	}()
	if full && next < orgSince {
		orgSince = 0
	}
	var missing []string
	if full && orgSince > 0 {
		// A prior attempt may have held an absent org offline after checkpointing its revision.
		missing, err = k.store.Chat().MissingTenantIDs(ctx)
		if err != nil {
			return err
		}
	}
	var stored map[string]store.TenantSyncRow
	if full {
		// A full read lists every org; one query finds those already applied as listed, so
		// thousands of unchanged orgs cost no per-org database round trips.
		if stored, err = k.store.Chat().TenantSyncSnapshot(ctx); err != nil {
			return err
		}
	}
	// Normally each org is its own batch. Ties must checkpoint together so no org is skipped.
	// A batch whose orgs were all unchanged defers its checkpoint to the next write: losing it
	// to a deadline only repeats comparisons.
	var deferred int64
	for rest := orgs; len(rest) > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		rev := rest[0].Revision
		i := 1
		for i < len(rest) && rest[i].Revision == rev {
			i++
		}
		applied := false
		for _, o := range rest[:i] {
			if (rev > orgSince || slices.Contains(missing, o.ID)) && !k.listedOrgUnchanged(stored, o) {
				if err := k.applyListedOrg(ctx, o); err != nil {
					return err
				}
				applied = true
			}
		}
		if rev > orgSince {
			deferred = rev
			if applied {
				if err := k.checkpoint(ctx, orgKey, rev); err != nil {
					return err
				}
				deferred = 0
			}
		}
		rest = rest[i:]
	}
	if deferred > 0 {
		if err := k.checkpoint(ctx, orgKey, deferred); err != nil {
			return err
		}
	}
	if full {
		if err := k.checkMissing(ctx, orgs, startup); err != nil {
			return err
		}
		if err := k.checkpoint(ctx, settingOrgsRevision, next); err != nil {
			return err
		}
		if err := k.checkpoint(ctx, settingErasedRevision, erased); err != nil {
			return err
		}
	}
	// Sync times come from the database clock (store: dbUnixNowSQL), shared by every replica.
	if full && !startup {
		return k.store.Chat().FinishTenancyFullSync(ctx)
	}
	// Ages are on the database clock. A stamp ahead of it is replaced at once.
	age := time.Duration(revision(settings[store.TenancyDBNowKey])-revision(settings[SettingSyncedAt])) * time.Second
	if full || next != orgSince || erased != erasedSince || age >= syncFreshnessEvery || age < 0 {
		return k.store.Chat().StampTenancySynced(ctx)
	}
	return nil
}

func readListedOrgs(ctx context.Context, dir *suitedir.Client, since int64) ([]suitedir.Org, int64, error) {
	var orgs []suitedir.Org
	for {
		page, next, err := dir.Orgs(ctx, since)
		if err != nil {
			return nil, 0, err
		}
		if len(page) == 0 || next >= page[len(page)-1].Revision {
			return append(orgs, page...), next, nil
		}
		if next <= since {
			return nil, 0, errors.New("sso: org list did not advance")
		}
		// At the library's page cap, the final revision may be split across calls.
		i, _ := slices.BinarySearchFunc(page, next+1, func(o suitedir.Org, rev int64) int { return cmp.Compare(o.Revision, rev) })
		orgs = append(orgs, page[:i]...)
		since = next
	}
}

func revision(v string) int64 {
	n, _ := strconv.ParseInt(v, 10, 64)
	return max(n, 0)
}

func (k *KyIdentityClient) checkpoint(ctx context.Context, key string, rev int64) error {
	if key == "" {
		return nil
	}
	return k.store.Settings().SetSetting(ctx, key, strconv.FormatInt(rev, 10))
}

// listedOrgUnchanged reports whether applyListedOrg would write nothing for o: the stored
// tenant and directory rows already hold o's revision, status, enablement, quotas and region,
// the tenant's effective status is the one that snapshot yields in this deployment's cells,
// and no missing mark or revocation is outstanding. Anything else (a restore's suspended rows,
// a conflicting same-revision snapshot, refused quotas, a changed cell set) is applied as before.
func (k *KyIdentityClient) listedOrgUnchanged(stored map[string]store.TenantSyncRow, o suitedir.Org) bool {
	if stored == nil || !config.IsCanonicalUUID(o.ID) {
		return false
	}
	r, ok := stored[o.ID]
	if !ok {
		// No tenant row: applyListedOrg creates none for another cell's org, and reads nothing else.
		return len(k.tenancy.Cells) > 0 && !slices.Contains(k.tenancy.Cells, o.HomeRegion) && o.ID != k.tenancy.StaffOrgID
	}
	if !r.HasDirectory || r.Missing || r.PendingRevocation {
		return false
	}
	if r.Status == store.TenantStatusDeleted {
		// Terminal: a stored deletion takes only a missing region from a later snapshot.
		return r.Directory.HomeRegion != "" || o.HomeRegion == ""
	}
	quotas, qerr := parseTenantQuotas(o.Quotas)
	if qerr != nil {
		return false // keep auditing a refused snapshot on every full read
	}
	status := listedStatus(o.Status)
	effective := status
	if status != store.TenantStatusDeleted && (!o.Enabled || !r.Served) {
		effective = store.TenantStatusSuspended
	}
	d := r.Directory
	return d.Revision == o.Revision && r.LifecycleRevision == o.Revision && d.Status == status &&
		d.Enabled == o.Enabled && d.Valid && d.Quotas == quotas && d.HomeRegion == o.HomeRegion && d.Export == listedExport(o) &&
		r.Status == effective
}

// applyListedOrg applies one org as KyIdentity lists it.
func (k *KyIdentityClient) applyListedOrg(ctx context.Context, o suitedir.Org) error {
	if !config.IsCanonicalUUID(o.ID) {
		return nil // never an org of ours
	}
	status := listedStatus(o.Status)
	if status == store.TenantStatusDeleted && k.tenancy.StaffOrgID != "" && o.ID == k.tenancy.StaffOrgID {
		k.auditSync(ctx, "tenancy.staff_org_delete_refused", o.ID, "")
		return ErrSyncStaffOrgProtected
	}
	if !o.Enabled && status == store.TenantStatusActive {
		status = store.TenantStatusSuspended
	}
	chat := k.store.Chat()
	home := o.HomeRegion
	// Every cell serves the staff org (store: cellServedSQL), under its own listed region.
	if len(k.tenancy.Cells) > 0 && !slices.Contains(k.tenancy.Cells, home) && o.ID != k.tenancy.StaffOrgID {
		// Another cell's org (C5): never create it here. One already here is recorded with
		// its cell below, which suspends it and revokes its grants.
		if _, err := chat.GetTenant(ctx, o.ID); errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		status = store.TenantStatusSuspended
	}
	if _, err := chat.EnsureTenant(ctx, o.ID); err != nil {
		return err
	}
	missing, err := chat.TenantMissing(ctx, o.ID)
	if err != nil {
		return err
	}
	quotas, qerr := parseTenantQuotas(o.Quotas)
	if err := chat.ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: o.ID, Revision: o.Revision, Status: listedStatus(o.Status), Enabled: o.Enabled, Valid: qerr == nil, Quotas: quotas, HomeRegion: home, Export: listedExport(o)}); err != nil {
		return err
	}
	if qerr != nil {
		k.auditSync(ctx, "tenancy.quotas_refused", o.ID, "")
	}
	if missing && status == store.TenantStatusActive && qerr == nil {
		if stillMissing, err := chat.TenantMissing(ctx, o.ID); err != nil {
			return err
		} else if !stillMissing {
			k.auditSync(ctx, "tenancy.org_found", o.ID, "")
		}
	}
	return nil
}

// checkMissing holds offline each active org a complete full read did not list, unless more
// are missing than max(5% of active orgs, 3) or than half the customer orgs: then it holds none
// and audits the abort, since a wrong issuer, a paging bug or an empty answer must not take
// orgs offline wholesale.
func (k *KyIdentityClient) checkMissing(ctx context.Context, listed []suitedir.Org, startup bool) error {
	active, err := k.store.Chat().ActiveTenantIDs(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(listed))
	for _, o := range listed {
		seen[o.ID] = true
	}
	var missing []string
	customers := 0
	for _, id := range active {
		if id == k.tenancy.StaffOrgID {
			continue
		}
		customers++
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	// The guard also refuses an answer missing more than half the customer orgs (an empty list,
	// or one naming none of ours): on a small install max(5%, 3) alone would let it through.
	if len(missing) > max(len(active)*5/100, 3) || 2*len(missing) > customers {
		log.Printf("[TENANCY] ALERT: %d of %d active orgs missing from KyIdentity's list; holding none offline", len(missing), len(active))
		k.auditSync(ctx, "tenancy.sync_aborted", "", fmt.Sprintf("missing=%d active=%d", len(missing), len(active)))
		return nil
	}
	if startup {
		log.Printf("[TENANCY] ALERT: %d active org(s) missing from KyIdentity's list at start; the next full read decides", len(missing))
		return nil
	}
	for _, id := range missing {
		marked, err := k.store.Chat().MarkTenantMissing(ctx, id, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if marked {
			log.Printf("[TENANCY] ALERT: an org is missing from KyIdentity's list and is held offline")
			k.auditSync(ctx, "tenancy.org_missing", id, "")
		}
	}
	return nil
}

// syncErased checkpoints a subject once the first step of its erasure is committed: what is left then
// is recorded and goes on by itself (api.ContinueErasures), and must not hold up the org list.
func (k *KyIdentityClient) syncErased(ctx context.Context, since int64, key string) (int64, error) {
	for {
		var body struct {
			Subjects []struct {
				Sub      string `json:"sub"`
				OrgID    string `json:"org_id"`
				Revision int64  `json:"revision"`
			} `json:"subjects"`
			Next string `json:"next"`
		}
		q := url.Values{"since": {strconv.FormatInt(since, 10)}, "limit": {"500"}}
		if err := k.SuiteRequest(ctx, http.MethodGet, "erased", q, nil, &body, 1<<20); err != nil {
			return 0, err
		}
		// Validate the whole page before writing any cursor: a malformed order must never hide an erasure.
		last := since
		for _, s := range body.Subjects {
			if s.Sub == "" || s.Revision <= last {
				return 0, errors.New("sso: erased list: malformed entry")
			}
			last = s.Revision
		}
		for _, s := range body.Subjects {
			if _, err := k.eraseSubject(ctx, s.Sub, strings.TrimSpace(s.OrgID)); err != nil {
				return 0, err
			}
			if err := k.checkpoint(ctx, key, s.Revision); err != nil {
				return 0, err
			}
			since = s.Revision
		}
		if body.Next == "" || len(body.Subjects) == 0 {
			return since, nil
		}
	}
}

// revokeTenant ends everything live in an org that stopped serving. A deleted org's sessions end
// with it (session_revoked: clients delete their local data). Any other org may serve again, so
// its sessions stay and are refused as org_not_active meanwhile. ended reports which was done.
func (k *KyIdentityClient) revokeTenant(ctx context.Context, orgID string) (ended bool, err error) {
	tenant, err := k.store.Chat().GetTenant(ctx, orgID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	ended = err == nil && tenant.Status == store.TenantStatusDeleted
	endGrants, endLive := k.store.Sessions().PauseUserGrants, k.onUserPaused
	if ended {
		endGrants, endLive = k.store.Sessions().DeleteUserSessions, k.onUserRevoked
	}
	sweep := k.takeSweep(orgID, ended)
	defer func() { k.keepSweep(orgID, sweep, err == nil) }()
	var failed []error
	end := func(id string) {
		err := endGrants(ctx, id)
		if err != nil {
			err = fmt.Errorf("revoke %s: %w", id, err)
		}
		if endLive != nil {
			if lerr := endLive(ctx, id); lerr != nil {
				err = errors.Join(err, fmt.Errorf("revoke %s live state: %w", id, lerr))
			}
		}
		sweep.members[id] = err == nil
		if err != nil {
			failed = append(failed, err)
		}
	}
	var again []string // failed in an earlier try: last, so that one that hangs holds up nobody else
	for id, done := range sweep.members {
		if !done {
			again = append(again, id)
		}
	}
	if k.onTenantRevoked != nil {
		if err := k.onTenantRevoked(ctx, orgID); err != nil {
			failed = append(failed, fmt.Errorf("publish tenant revocation: %w", err))
		}
	}
	const pageSize = 1000
	for offset := 0; ; offset += pageSize {
		users, total, err := k.store.Users().ListUsers(ctx, offset, pageSize, store.UserFilter{OrgID: orgID})
		if err != nil {
			return ended, err
		}
		for _, u := range users {
			if _, tried := sweep.members[u.ID]; tried {
				continue
			}
			if err := ctx.Err(); err != nil {
				return ended, errors.Join(append(failed, err)...)
			}
			end(u.ID)
		}
		if len(users) == 0 || offset+len(users) >= total {
			break
		}
	}
	for _, id := range again {
		if err := ctx.Err(); err != nil {
			return ended, errors.Join(append(failed, err)...)
		}
		end(id)
	}
	return ended, errors.Join(failed...)
}

// tenantSweep is how far the sweep of an org came when its time ran out: each member tried, and
// whether that member is done. The next try goes on from there, so an org of any size gets done.
type tenantSweep struct {
	ended   bool
	at      time.Time
	members map[string]bool
}

// sweepKeptFor is how long an unfinished sweep counts. The syncs of the one replica that runs them
// are 10 s apart; after a longer pause another replica may have finished the org and reopened it.
const sweepKeptFor = time.Minute

func (k *KyIdentityClient) takeSweep(orgID string, ended bool) *tenantSweep {
	k.sweepMu.Lock()
	defer k.sweepMu.Unlock()
	s := k.tenantSweeps[orgID]
	delete(k.tenantSweeps, orgID)
	if s == nil || s.ended != ended || time.Since(s.at) > sweepKeptFor {
		return &tenantSweep{ended: ended, members: map[string]bool{}}
	}
	return s
}

func (k *KyIdentityClient) keepSweep(orgID string, s *tenantSweep, done bool) {
	if done {
		return
	}
	k.sweepMu.Lock()
	defer k.sweepMu.Unlock()
	if k.tenantSweeps == nil {
		k.tenantSweeps = map[string]*tenantSweep{}
	}
	s.at = time.Now()
	k.tenantSweeps[orgID] = s
}

func (k *KyIdentityClient) auditSync(ctx context.Context, action, orgID, details string) {
	resource := ""
	if orgID != "" {
		resource = "tenant:" + orgID
	}
	actx, cancel := aside(ctx)
	defer cancel()
	if err := k.store.Audit().LogAudit(actx, &store.AuditRecord{UserID: "system", Action: action, Resource: resource, Details: details}); err != nil {
		log.Printf("[AUDIT] %s not recorded: %v", action, err)
	}
}

// startupFreshnessRead bounds the fallback read of the last sync's time. It runs on its own
// context: the start-up read that failed may have spent the caller's deadline.
const startupFreshnessRead = 10 * time.Second

// StartupSync is every multi-mode replica's start: a full read before serving. If KyIdentity
// cannot answer, the replica may still serve while the database records a sync younger than
// StartupSyncMaxAge; otherwise (a fresh install, or a restore of an older backup) it must not.
func (k *KyIdentityClient) StartupSync(ctx context.Context) error {
	err := k.SyncTenancy(ctx, true, true)
	if err == nil {
		return nil
	}
	return k.startupFallback(ctx, err)
}

// StartupSyncWithin is StartupSync that waits at most wait for the read. If the read is still
// running then and any replica recorded a sync within StartupSyncMaxAge, the replica serves on
// the stored snapshot while the read finishes in the background under ctx. With no such sync it
// keeps waiting until the read ends (ctx bounds it), so a fresh install or restore still fails
// closed. The returned channel closes once the read has ended; ctx must outlive it.
func (k *KyIdentityClient) StartupSyncWithin(ctx context.Context, wait time.Duration) (<-chan struct{}, error) {
	result := make(chan error, 1)
	ended := make(chan struct{})
	started := time.Now()
	go func() { result <- k.SyncTenancy(ctx, true, true) }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-result:
		close(ended)
		if err == nil {
			return ended, nil
		}
		return ended, k.startupFallback(ctx, err)
	case <-timer.C:
	}
	if age, ok := k.lastSyncAge(ctx); ok {
		log.Printf("[TENANCY] start-up read still running after %s; serving on the last sync (%s ago) while it finishes", wait, age.Round(time.Second))
		go func() {
			defer close(ended)
			if err := <-result; err != nil {
				log.Printf("[TENANCY] background start-up read failed after %s: %v; the leased sync retries", time.Since(started).Round(time.Second), err)
				return
			}
			log.Printf("[TENANCY] background start-up read finished after %s", time.Since(started).Round(time.Second))
		}()
		return ended, nil
	}
	log.Printf("[TENANCY] start-up read still running after %s and no sync within %s on record; waiting for it", wait, StartupSyncMaxAge)
	err := <-result
	close(ended)
	if err == nil {
		return ended, nil
	}
	return ended, k.startupFallback(ctx, err)
}

// startupFallback decides a start whose read failed: serve on a recent recorded sync, or refuse.
func (k *KyIdentityClient) startupFallback(ctx context.Context, err error) error {
	if _, ok := k.lastSyncAge(ctx); ok {
		log.Printf("[TENANCY] KyIdentity read failed at start (%v); serving on the last sync and retrying", err)
		return nil
	}
	return fmt.Errorf("tenancy: no KyIdentity sync within %s and KyIdentity unreachable: %w", StartupSyncMaxAge, err)
}

// lastSyncAge reads how long ago, on the database clock, any replica recorded a sync, on a
// fresh short deadline detached from ctx's, and reports whether that is fresh (SyncAgeFresh).
func (k *KyIdentityClient) lastSyncAge(ctx context.Context) (time.Duration, bool) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startupFreshnessRead)
	defer cancel()
	age, err := k.store.Chat().TenancySettingAge(rctx, SettingSyncedAt)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("[TENANCY] last sync time unreadable: %v", err)
		}
		return 0, false
	}
	if age < -SyncAgeTolerance {
		log.Printf("[TENANCY] ALERT: last sync time is %s ahead of the database clock; not trusting it", (-age).Round(time.Second))
	}
	return age, SyncAgeFresh(age)
}

// FullSyncDue reports whether the daily full read is due.
func (k *KyIdentityClient) FullSyncDue(ctx context.Context) bool {
	age, err := k.store.Chat().TenancySettingAge(ctx, SettingFullSyncAt)
	return err != nil || !SyncAgeFresh(age) // a time ahead of the database clock never postpones it
}

// sweepPending ends the sessions of each org waiting for it, on its own: one that fails is logged,
// keeps its pending row (which refuses it whatever its status) and is tried again by the next sync.
// Each gets half of the time left, the last one all of it, so one that hangs does not hold up the
// others.
func (k *KyIdentityClient) sweepPending(ctx context.Context, ids []string) {
	for i, id := range ids {
		if ctx.Err() != nil {
			return
		}
		octx, cancel := ctx, context.CancelFunc(func() {})
		if i < len(ids)-1 {
			octx, cancel = halfOf(ctx)
		}
		err := k.finishRevocation(octx, id)
		cancel()
		if err != nil {
			log.Printf("[TENANCY] ALERT: org %s stays offline, its sessions could not be ended (the next sync tries again): %v", id, firstOf(err))
		}
	}
}

// rotated starts ids at another one each time: the first gets the most time.
func (k *KyIdentityClient) rotated(ids []string) []string {
	if len(ids) == 0 {
		return ids
	}
	k.sweepMu.Lock()
	defer k.sweepMu.Unlock()
	k.sweepStart++
	i := k.sweepStart % len(ids)
	return slices.Concat(ids[i:], ids[:i])
}

func halfOf(ctx context.Context) (context.Context, context.CancelFunc) {
	if d, ok := ctx.Deadline(); ok {
		return context.WithTimeout(ctx, time.Until(d)/2)
	}
	return context.WithCancel(ctx)
}

// firstOf is err, or the first of several joined ones and their number: an org may have thousands
// of members, and each of them failed.
func firstOf(err error) error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		if all := j.Unwrap(); len(all) > 1 {
			return fmt.Errorf("%w (and %d more)", all[0], len(all)-1)
		}
	}
	return err
}

// finishRevocation sweeps an org and drops its pending row once the sweep succeeded.
func (k *KyIdentityClient) finishRevocation(ctx context.Context, id string) error {
	ended, err := k.revokeTenant(ctx, id)
	if err != nil {
		return err
	}
	return k.store.Chat().CompleteTenantRevocation(ctx, id, ended)
}
