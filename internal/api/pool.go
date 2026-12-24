package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

// The org storage pool (multi mode): KyIdentity's POST /api/suite/storage takes each org's
// absolute attachment bytes and answers with a grant, a ceiling this app may fill until it
// expires (KyIdentity docs/SUITE-DIRECTORY.md, "Storage pool"). The upload path checks the grant
// under the tenant lock; this file fetches and refreshes it.

const (
	// poolWantBytes is the headroom asked for beyond current usage.
	poolWantBytes = 256 << 20
	// poolReportBatch is KyIdentity's per-request maximum.
	poolReportBatch = 500
	// poolRefreshBefore reports again while this much of a grant's lifetime is left, so a
	// grant (15 minutes) is renewed about every 5 minutes even for an idle org.
	poolRefreshBefore = 10 * time.Minute
	// poolSyncTimeout bounds each batch of reports, and the one an upload makes when its org has no
	// usable grant.
	poolSyncTimeout = 5 * time.Second
	// maxPoolTTL caps the grant lifetime this app accepts.
	maxPoolTTL = 15 * time.Minute
)

type poolReport struct {
	OrgID     string `json:"org_id"`
	UsedBytes int64  `json:"used_bytes"`
	Seq       int64  `json:"seq"`
	WantBytes int64  `json:"want_bytes"`
}

type poolResult struct {
	OrgID        string `json:"org_id"`
	Result       string `json:"result"`
	Seq          int64  `json:"seq"`
	CeilingBytes int64  `json:"ceiling_bytes"`
	TTLSeconds   int64  `json:"ttl_seconds"`
}

// poolActive reports whether tenantID's writes are checked against the pool: customer orgs in
// multi mode. The staff org and org-less operators are not in any pool.
func (s *Server) poolActive(tenantID string) bool {
	return s.config.Tenancy.IsMultiTenant() && tenantID != store.DefaultTenantID && tenantID != s.config.Tenancy.StaffOrgID &&
		config.IsCanonicalUUID(tenantID)
}

// postPoolReports sends one batch to KyIdentity and returns the results by org.
func (s *Server) postPoolReports(ctx context.Context, reports []poolReport) (map[string]poolResult, error) {
	var out struct {
		Results *[]poolResult `json:"results"`
	}
	if err := s.kyidentity.SuiteRequest(ctx, http.MethodPost, "storage", nil, map[string]any{"reports": reports}, &out, 1<<20); err != nil {
		return nil, err
	}
	if out.Results == nil { // null, {} or another object: not KyIdentity's answer
		return nil, errors.New("storage report: the answer has no results")
	}
	sent := make(map[string]bool, len(reports))
	for _, r := range reports {
		sent[r.OrgID] = true
	}
	byOrg := make(map[string]poolResult, len(*out.Results))
	for _, r := range *out.Results {
		if sent[r.OrgID] { // an answer about an org we did not report is ignored
			byOrg[r.OrgID] = r
		}
	}
	return byOrg, nil
}

// lockPoolReport serializes exchanges for the one shared org/app grant across
// replicas. Sequence fencing alone cannot make an older cold response usable while
// a newer request is still in flight. Wait only within the report's deadline.
func (s *Server) lockPoolReport(ctx context.Context, name, holder string, wait bool) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		ok, err := s.store.AcquireLease(ctx, name, holder, 2*poolSyncTimeout)
		if err != nil || ok {
			return err
		}
		if !wait {
			return store.ErrPoolUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// PoolGrantRetryEvery is how often every replica stores the grants it still holds
// (StoreHeldPoolGrants); heldPoolLease is how long each retry keeps their orgs' report leases.
const (
	PoolGrantRetryEvery = 10 * time.Second
	heldPoolLease       = 3 * PoolGrantRetryEvery
	heldPoolRenewWait   = 3 * time.Second // for all renewals of a retry: the writes keep the rest
)

func poolLeaseName(tenantID string) string { return "pool-report:" + tenantID }

// heldPoolGrant is a grant not stored yet and the holder of its org's report lease.
type heldPoolGrant struct {
	store.PoolGrant
	holder string
}

// heldPoolGrants are grants whose write failed or skipped their org's locked row, one per org. A new report number would make a
// held grant void, and lose it if that report fails, so until it is stored the org is not
// reported again: here because it stays listed until the write succeeded, on other replicas
// because its report lease is kept and renewed (StoreHeldPoolGrants). If this replica stops or
// cannot renew, the lease ends by itself and another replica reports the org. Only if KyIdentity
// gives no answer from then on does the org's old grant go on counting, for the outage grace.
type heldPoolGrants struct {
	mu     sync.Mutex
	grants map[string]heldPoolGrant
}

func (h *heldPoolGrants) keep(grants []store.PoolGrant, holder string) {
	if len(grants) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.grants == nil {
		h.grants = make(map[string]heldPoolGrant)
	}
	for _, g := range grants {
		if old, ok := h.grants[g.TenantID]; !ok || old.Seq < g.Seq {
			h.grants[g.TenantID] = heldPoolGrant{g, holder}
		}
	}
	log.Printf("[POOL] %d storage grants not stored yet (retried before the next report)", len(h.grants))
}

// list returns the grant held for tenantID, or every one when it is empty.
func (h *heldPoolGrants) list(tenantID string) []heldPoolGrant {
	h.mu.Lock()
	defer h.mu.Unlock()
	var grants []heldPoolGrant
	for id, g := range h.grants {
		if tenantID == "" || id == tenantID {
			grants = append(grants, g)
		}
	}
	return grants
}

// drop forgets a grant that was stored, or that a later report superseded.
func (h *heldPoolGrants) drop(g store.PoolGrant) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.grants[g.TenantID].PoolGrant == g {
		delete(h.grants, g.TenantID)
	}
}

func (h *heldPoolGrants) has(tenantID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.grants[tenantID]
	return ok
}

// split sorts report leases into those of orgs with a grant held under them and the others.
func (h *heldPoolGrants) split(leases []store.Lease) (kept, done []store.Lease) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range leases {
		if g, ok := h.grants[strings.TrimPrefix(l.Name, poolLeaseName(""))]; ok && g.holder == l.Holder {
			kept = append(kept, l)
		} else {
			done = append(done, l)
		}
	}
	return kept, done
}

// StoreHeldPoolGrants tries again to store the grants this replica still holds. Every replica
// runs it each PoolGrantRetryEvery: the one that holds a grant need not be the one reporting.
func (s *Server) StoreHeldPoolGrants(ctx context.Context) error {
	return s.storeHeldPoolGrants(ctx, "")
}

// storeHeldPoolGrants is StoreHeldPoolGrants for one org, or for all when tenantID is empty. It
// renews every held org's report lease first and releases it once the grant is stored. Runs may
// overlap: storing a grant again changes nothing, and each releases what is no longer held. No
// step waits for one org's locked row, and none takes a statement per org or per holder.
func (s *Server) storeHeldPoolGrants(ctx context.Context, tenantID string) error {
	held := s.poolHeld.list(tenantID)
	if len(held) == 0 {
		return nil
	}
	leases := make([]store.Lease, len(held))
	for i, g := range held {
		leases[i] = store.Lease{Name: poolLeaseName(g.TenantID), Holder: g.holder}
	}
	var failed []error
	renewCtx, cancel := context.WithTimeout(ctx, heldPoolRenewWait)
	for batch := range slices.Chunk(leases, poolReportBatch) {
		if _, err := s.store.AcquireLeases(renewCtx, batch, heldPoolLease); err != nil {
			failed = append(failed, err)
		}
	}
	cancel()
	// A lease that was lost or could not be renewed stops no write: the report number fences it.
	for batch := range slices.Chunk(held, poolReportBatch) {
		grants := make([]store.PoolGrant, len(batch))
		for i, g := range batch {
			grants[i] = g.PoolGrant
		}
		_, busy, err := s.store.Chat().SetPoolGrants(ctx, grants)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		if len(busy) > 0 {
			failed = append(failed, store.ErrPoolUnavailable)
		}
		for _, g := range grants {
			if !slices.Contains(busy, g.TenantID) {
				s.poolHeld.drop(g)
			}
		}
	}
	_, done := s.poolHeld.split(leases)
	s.releasePoolLeases(ctx, done)
	return errors.Join(failed...)
}

func (s *Server) releasePoolLeases(ctx context.Context, leases []store.Lease) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	for batch := range slices.Chunk(leases, poolReportBatch) {
		if err := s.store.ReleaseLeases(ctx, batch); err != nil {
			log.Printf("[POOL] report lease release failed (expires automatically): %v", err)
		}
	}
}

// finishPoolReport ends an exchange: it releases its leases, except that an org whose grant is
// held keeps its own for heldPoolLease.
func (s *Server) finishPoolReport(ctx context.Context, leases []store.Lease) {
	if kept, _ := s.poolHeld.split(leases); len(kept) > 0 {
		extendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_, err := s.store.AcquireLeases(extendCtx, kept, heldPoolLease)
		cancel()
		if err != nil {
			log.Printf("[POOL] report lease of a held grant not extended (retried): %v", err)
		}
	}
	// Asked again: a retry may have stored a grant, and released its lease, before the extension.
	_, done := s.poolHeld.split(leases)
	s.releasePoolLeases(ctx, done)
}

// poolRun counts one periodic run for its log line: every due org is stored, skipped (one of the
// three reasons) or failed. An org whose answer was no longer current when it arrived counts as failed.
type poolRun struct {
	due, stored                     int
	held                            int // its last grant is not stored yet
	leased                          int // another replica or an upload is reporting it
	unnumbered                      int // its row is locked, or its sequence awaits reconciliation
	list, number, kyidentity, store time.Duration
}

// String is counts and times only, never an org ID.
func (r poolRun) String() string {
	skipped := r.held + r.leased + r.unnumbered
	ms := func(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
	return fmt.Sprintf("due=%d stored=%d skipped=%d (held=%d leased=%d unnumbered=%d) failed=%d list=%s number=%s kyidentity=%s store=%s",
		r.due, r.stored, skipped, r.held, r.leased, r.unnumbered, r.due-r.stored-skipped, ms(r.list), ms(r.number), ms(r.kyidentity), ms(r.store))
}

// poolFailures is the distinct failures in err on one line, without the orgs skipped (poolRun
// counts those).
func poolFailures(err error) string {
	if err == nil {
		return ""
	}
	var out []string
	for line := range strings.Lines(err.Error()) {
		if line = strings.TrimSpace(line); line != store.ErrPoolUnavailable.Error() && !slices.Contains(out, line) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "; ")
}

// reportPool is the periodic reporter: contended orgs retry on a later tick without
// holding up other orgs or later batches. A single upload may wait for its own exchange.
func (s *Server) reportPool(ctx context.Context, usages []store.PoolUsage, run *poolRun) error {
	// Batches are independent (their own leases and time limit): one that fails does not hold
	// up the orgs of the next, until the run itself is out of time.
	var failed []error
	for len(usages) > 0 && ctx.Err() == nil {
		batch := usages[:min(len(usages), poolReportBatch)]
		usages = usages[len(batch):]
		if err := s.reportPoolBatch(ctx, batch, false, run); err != nil {
			failed = append(failed, err)
		}
	}
	if len(usages) > 0 {
		failed = append(failed, ctx.Err())
	}
	return errors.Join(failed...)
}

// reportPoolBatch reports one batch in a fixed number of database round trips, however many
// orgs it holds: one statement takes every org's lease, one transaction numbers every report,
// one request goes to KyIdentity, one transaction stores the grants and one statement releases the leases.
// With wait (one org's upload), a lease another exchange holds is waited for. It adds its counts
// and times to run.
func (s *Server) reportPoolBatch(ctx context.Context, batch []store.PoolUsage, wait bool, run *poolRun) error {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.poolBatchLimit, poolSyncTimeout))
	defer cancel()
	var blocked []error
	skip := func(reason *int, orgs int) {
		*reason += orgs
		if orgs > 0 {
			blocked = append(blocked, store.ErrPoolUnavailable)
		}
	}
	at := time.Now()
	lap := func(step *time.Duration) { // the time since the last step ended
		now := time.Now()
		*step, at = *step+now.Sub(at), now
	}
	ready := make([]store.PoolUsage, 0, len(batch))
	for _, u := range batch {
		if s.poolHeld.has(u.TenantID) {
			skip(&run.held, 1)
			continue
		}
		ready = append(ready, u)
	}
	if batch = ready; len(batch) == 0 {
		return errors.Join(blocked...)
	}
	holder := uuid.NewString()
	leases := make([]store.Lease, len(batch))
	for i, u := range batch {
		leases[i] = store.Lease{Name: poolLeaseName(u.TenantID), Holder: holder}
	}
	held, err := s.store.AcquireLeases(ctx, leases, 2*poolSyncTimeout)
	defer func() {
		s.finishPoolReport(ctx, slices.DeleteFunc(leases, func(l store.Lease) bool { return !slices.Contains(held, l.Name) }))
		lap(&run.store)
	}()
	if err != nil {
		lap(&run.number)
		return err
	}
	if len(held) < len(leases) {
		taken := make(map[string]bool, len(held))
		for _, name := range held {
			taken[name] = true
		}
		for _, l := range leases {
			if taken[l.Name] {
				continue
			}
			if !wait {
				skip(&run.leased, 1)
				continue
			}
			if err := s.lockPoolReport(ctx, l.Name, holder, true); err != nil {
				return err
			}
			held = append(held, l.Name)
		}
	}
	tenants := make([]string, len(held))
	for i, name := range held {
		tenants[i] = strings.TrimPrefix(name, poolLeaseName(""))
	}
	chat := s.store.Chat()
	numbered, skipped, err := chat.NextPoolReports(ctx, tenants)
	lap(&run.number)
	if err != nil {
		return err
	}
	skip(&run.unnumbered, len(skipped))
	if len(numbered) == 0 {
		return errors.Join(blocked...)
	}
	reports := make([]poolReport, len(numbered))
	for i, n := range numbered {
		reports[i] = poolReport{OrgID: n.TenantID, UsedBytes: n.Used, Seq: n.Seq, WantBytes: poolWantBytes}
	}
	results, err := s.postPoolReports(ctx, reports)
	lap(&run.kyidentity)
	if sso.SuiteRefused(err) {
		return errors.Join(err, chat.EndPoolOutageGrace(ctx, numbered))
	}
	if err != nil {
		return err // no answer: the last grants count through the outage (store.poolCeilingTx)
	}
	var grants []store.PoolGrant
	var ungranted []store.PoolReportNumber // answered, but without a grant this app can use
	type staleReport struct {
		orgID         string
		sent, current int64
	}
	var stale []staleReport
	for _, n := range numbered {
		r := results[n.TenantID]
		// KyIdentity requires a grant's lifetime to start no later than its report was sent.
		grant := store.PoolGrant{TenantID: n.TenantID, Seq: n.Seq, ReportedBytes: n.Used, NumberedAtMs: n.AtMs}
		switch r.Result {
		case "ok":
			ttl := time.Duration(r.TTLSeconds) * time.Second
			if r.Seq != n.Seq || r.CeilingBytes < 0 || ttl <= 0 || ttl > maxPoolTTL {
				ungranted = append(ungranted, n) // not an answer to this report
				continue
			}
			grant.CeilingBytes, grant.ExpiresAtMs = r.CeilingBytes, n.AtMs+ttl.Milliseconds()
			grants = append(grants, grant)
		case "stale":
			stale = append(stale, staleReport{n.TenantID, n.Seq, r.Seq})
		case "unknown_org":
			// Not a pool member KyIdentity knows: nothing may be added until it is.
			grant.ExpiresAtMs = n.AtMs + maxPoolTTL.Milliseconds()
			grants = append(grants, grant)
		default:
			ungranted = append(ungranted, n)
		}
	}
	stored, busy, err := chat.SetPoolGrants(ctx, grants)
	if err != nil {
		s.poolHeld.keep(grants, holder) // storing one again changes nothing
		blocked = append(blocked, err)
	}
	run.stored += stored
	if len(busy) > 0 {
		s.poolHeld.keep(slices.DeleteFunc(grants, func(g store.PoolGrant) bool { return !slices.Contains(busy, g.TenantID) }), holder)
		skip(&run.held, len(busy))
	}
	if err := chat.EndPoolOutageGrace(ctx, ungranted); err != nil {
		blocked = append(blocked, err)
	}
	// After the grants: each takes a statement of its own.
	for _, r := range stale {
		// A newer writer or restored database needs explicit operator reconciliation.
		// Never jump past that writer automatically or keep a restored grant usable. If that
		// fence cannot be written the error is reported.
		if err := chat.RecordStalePoolReport(ctx, r.orgID, r.sent, r.current); err != nil {
			blocked = append(blocked, err)
			continue
		}
		log.Printf("[POOL] ALERT: report sequence requires offline operator reconciliation (docs/RESTORE.md, kymessages resume-storage-reports)")
	}
	return errors.Join(blocked...)
}

// RefreshPool is the leased reporter's tick: it reports each customer org whose usage changed,
// which has used half its grant, or whose grant is missing or nears expiry. Totals are absolute,
// so a lost or repeated report never drifts, and a restored database's true total goes out
// within one grant lifetime. It logs its own outcome: one line of counts and times for a run that
// had an org to report or failed, and one more naming what failed.
func (s *Server) RefreshPool(ctx context.Context, now time.Time) error {
	run, err := s.refreshPool(ctx, now, poolRefreshBefore)
	if errors.Is(ctx.Err(), context.Canceled) { // the server is stopping
		return err
	}
	if run.due > 0 || err != nil {
		log.Printf("[POOL] storage report: %s", run)
	}
	if failures := poolFailures(err); failures != "" {
		log.Printf("[POOL] storage report incomplete (retrying in a minute): %s", failures)
	}
	return err
}

func (s *Server) refreshPool(ctx context.Context, now time.Time, before time.Duration) (run poolRun, err error) {
	if !s.config.Tenancy.IsMultiTenant() || s.store == nil {
		return run, nil
	}
	start := time.Now()
	heldErr := s.StoreHeldPoolGrants(ctx)
	run.store = time.Since(start)
	start = time.Now()
	all, err := s.store.Chat().PoolUsages(ctx, now.UnixMilli(), "")
	run.list = time.Since(start)
	if err != nil {
		return run, errors.Join(heldErr, err)
	}
	var due []store.PoolUsage
	for _, u := range all {
		if !s.poolActive(u.TenantID) {
			continue
		}
		switch {
		case u.CeilingBytes == nil || u.ExpiresInMs == nil || u.ReportedBytes == nil,
			*u.ExpiresInMs < before.Milliseconds(),
			*u.ExpiresInMs > store.PoolGrantAhead.Milliseconds(), // dated by a wrong clock
			u.UsedBytes != *u.ReportedBytes,
			u.UsedBytes-*u.ReportedBytes >= (*u.CeilingBytes-*u.ReportedBytes)/2:
			due = append(due, u)
		}
	}
	run.due = len(due)
	err = s.reportPool(ctx, due, &run)
	return run, errors.Join(heldErr, err)
}

// refreshOrgPool reports one org at once, for an upload that found no usable grant.
func (s *Server) refreshOrgPool(ctx context.Context, tenantID string) error {
	ctx, cancel := context.WithTimeout(ctx, poolSyncTimeout)
	defer cancel()
	if err := s.storeHeldPoolGrants(ctx, tenantID); err != nil {
		return err
	}
	usage, err := s.store.Chat().PoolUsages(ctx, time.Now().UnixMilli(), tenantID)
	if err != nil {
		return err
	}
	if err := s.reportPoolBatch(ctx, usage, true, new(poolRun)); err != nil {
		log.Printf("[POOL] storage report failed: %v", err)
		return err
	}
	return nil
}

// writePoolError answers a pool refusal: full is 413 org_storage_full, unknown is 503.
// Neither names another app or its usage.
func (s *Server) writePoolError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, store.ErrPoolFull):
		s.writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": "Your plan's storage is full. Free up space, or manage your plan in your account.",
			"code":  "org_storage_full",
		})
	case errors.Is(err, store.ErrPoolUnavailable):
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Storage is temporarily unavailable. Try again shortly.",
			"code":  "pool_unavailable",
		})
	default:
		return false
	}
	return true
}
