package sso

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"golang.org/x/oauth2"
)

// KyIdentityClient manages interactions with the suite KyIdentity identity provider.
type KyIdentityClient struct {
	config  config.SSOConfig
	store   store.Store
	flow    *oauthFlow
	tenancy config.TenancyConfig

	logoutKeys logoutKeys

	// syncSlot applies directory updates one at a time (lockSync), so a read and its conditional
	// write see the same row. Ordering itself is persisted per subject (directory_sync_state).
	syncSlot chan struct{}
	// rejects counts refused deliveries since start, in memory only.
	rejects rejectCounter
	// onUserEnded fires after the commit that ended a user's access (role change, MFA reset,
	// deactivation, deletion). They may have signed in again since: it must leave that alone.
	onUserEnded func(ctx context.Context, userID string) error
	// onUserRevoked fires for each member of a deleted org, whose sessions are gone and who cannot
	// sign in again: everything of theirs ends.
	onUserRevoked func(ctx context.Context, userID string) error
	// onUserCheck fires for an event that applied nothing: maybe a repeat of one whose live connections
	// could not be told. It closes those without a valid session, never a newer sign-in's.
	onUserCheck func(ctx context.Context, userID string) error
	// onUserPaused fires for each member of an org that stopped serving but is not deleted: live
	// sockets and calls end, sessions stay.
	onUserPaused func(ctx context.Context, userID string) error
	// onUserAppOff fires for one person the app was turned off for: if still store.UserPaused, live sockets
	// and calls end, sessions and bot tokens stay.
	onUserAppOff func(ctx context.Context, userID string) error
	// onTenantRevoked fires when an org is suspended or deleted, before its members are revoked.
	onTenantRevoked func(ctx context.Context, orgID string) error
	// onUserErased deletes one person's data (user.erased, multi mode); its error fails the
	// delivery so KyIdentity retries.
	onUserErased  func(ctx context.Context, user *store.User) error
	finishErasure func(ctx context.Context, userID string) error

	// tenantSweeps are the unfinished sweeps of orgs (revokeTenant), guarded by sweepMu; sweepStart
	// counts the syncs, each of which begins at another waiting org.
	sweepMu      sync.Mutex
	tenantSweeps map[string]*tenantSweep
	sweepStart   int
}

func NewKyIdentityClient(cfg config.SSOConfig, st store.Store) *KyIdentityClient {
	flow := newOAuthFlow(cfg.KyIdentityIssuer, cfg.KyIdentityClientID, cfg.KyIdentitySecret)
	if managed := cfg.Installer; managed != nil {
		flow = newOAuthFlow(managed.IssuerURL, managed.ClientID, "")
	}
	return &KyIdentityClient{config: cfg, store: st, flow: flow, syncSlot: make(chan struct{}, 1)}
}

// SetTenancy enables strict org_id binding on directory webhooks in multi-tenant mode, and
// limits the admin role to the staff org.
func (k *KyIdentityClient) SetTenancy(t config.TenancyConfig) {
	k.tenancy = t
}

// OnTenantRevoked registers a callback invoked when an org is suspended or deleted.
func (k *KyIdentityClient) OnTenantRevoked(fn func(ctx context.Context, orgID string) error) {
	k.onTenantRevoked = fn
}

// OnUserErased registers the first step of an erasure (multi mode): afterwards nobody sees anything
// of the person and what is left is recorded. finish, unless nil, waits until nothing is.
func (k *KyIdentityClient) OnUserErased(fn func(ctx context.Context, user *store.User) error, finish func(ctx context.Context, userID string) error) {
	k.onUserErased, k.finishErasure = fn, finish
}

// OnUserEnded registers what ends the live state of a user whose access a delivery took.
func (k *KyIdentityClient) OnUserEnded(fn func(ctx context.Context, userID string) error) {
	k.onUserEnded = fn
}

// OnUserRevoked registers what ends the live state of a member of a deleted org.
func (k *KyIdentityClient) OnUserRevoked(fn func(ctx context.Context, userID string) error) {
	k.onUserRevoked = fn
}

// OnUserCheck registers what closes the live connections a user has left without a valid session.
func (k *KyIdentityClient) OnUserCheck(fn func(ctx context.Context, userID string) error) {
	k.onUserCheck = fn
}

// OnUserPaused registers what ends a member's live state when their org stops serving without
// being deleted.
func (k *KyIdentityClient) OnUserPaused(fn func(ctx context.Context, userID string) error) {
	k.onUserPaused = fn
}

// OnUserAppOff registers the callback for a person the app was turned off for.
func (k *KyIdentityClient) OnUserAppOff(fn func(ctx context.Context, userID string) error) {
	k.onUserAppOff = fn
}

// BuildAuthURL generates the authorization code URL with PKCE for KyIdentity.
// fresh asks the IdP for a new credential interaction instead of reusing its own session.
func (k *KyIdentityClient) BuildAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string, fresh bool, loginHint string) (string, error) {
	return k.buildAuthURL(ctx, redirectURI, state, verifier, nonce, fresh, loginHint, "")
}

// BuildKeyringAuthURL is BuildAuthURL for a hosted keyring handoff: keyringPK is the browser's
// X-Wing public key, validated before it joins the URL.
func (k *KyIdentityClient) BuildKeyringAuthURL(ctx context.Context, redirectURI, state, verifier, nonce, keyringPK string) (string, error) {
	if keyringPK == "" {
		return "", keyringhandoff.ErrPublicKey
	}
	return k.buildAuthURL(ctx, redirectURI, state, verifier, nonce, false, "", keyringPK)
}

// BuildNativeKeyringAuthURL builds an authorization URL using a client-supplied S256 PKCE
// code_challenge and X-Wing keyring_pk. When fresh is true, KyIdentity forces a fresh login
// (prompt=login&max_age=0) so e2eeFresh succeeds on first-device key setup.
func (k *KyIdentityClient) BuildNativeKeyringAuthURL(ctx context.Context, redirectURI, state, codeChallenge, nonce, keyringPK string, fresh bool) (string, error) {
	if keyringhandoff.ValidatePublicKey(keyringPK) != nil {
		return "", keyringhandoff.ErrPublicKey
	}
	if managed := k.config.Installer; managed != nil {
		if _, err := applysetup.Secret(managed.ClientSecretFile); err != nil {
			return "", err
		}
	}
	var opts []oauth2.AuthCodeOption
	if fresh {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	location, err := k.flow.authCodeURLWithChallenge(ctx, redirectURI, state, codeChallenge, nonce, opts...)
	if err != nil {
		return "", err
	}
	return keyringhandoff.WithKeyringPK(location, keyringPK)
}

func (k *KyIdentityClient) buildAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string, fresh bool, loginHint, keyringPK string) (string, error) {
	// The redirect uses cached issuer metadata, but a missing or unsafe managed secret still closes sign-in.
	if managed := k.config.Installer; managed != nil {
		if _, err := applysetup.Secret(managed.ClientSecretFile); err != nil {
			return "", err
		}
	}
	var opts []oauth2.AuthCodeOption
	if fresh {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	location, err := k.flow.authCodeURL(ctx, redirectURI, state, verifier, nonce, opts...)
	if err == nil && keyringPK != "" {
		location, err = keyringhandoff.WithKeyringPK(location, keyringPK)
	}
	if err != nil || loginHint == "" {
		return location, err
	}
	issuer, issuerErr := url.Parse(k.EffectiveIssuer())
	target, targetErr := url.Parse(location)
	if issuerErr != nil || targetErr != nil || target.Scheme != issuer.Scheme || target.Host != issuer.Host {
		return "", errors.New("login hint requires the KyIdentity issuer's authorization endpoint")
	}
	if hinted, err := ssoroute.WithLoginHint(location, loginHint); err == nil {
		return hinted, nil
	}
	return ssoroute.WithLoginHint(location, "")
}

// ExchangeCode exchanges the authorization code and verifier for identity claims.
func (k *KyIdentityClient) ExchangeCode(ctx context.Context, code, verifier, redirectURI, expectedNonce string) (*IdentityClaims, error) {
	flow, err := k.currentFlow(ctx)
	if err != nil {
		return nil, err
	}
	claims, err := flow.exchange(ctx, code, verifier, redirectURI, expectedNonce)
	if err != nil {
		return nil, err
	}
	claims.Provider = "kyidentity"
	claims.ClientID = flow.clientID
	return claims, nil
}

// DirectoryUser is the SCIM 2.0 User resource KyIdentity sends to a suite webhook. The event
// type and ID travel in the signed headers, not the body.
type DirectoryUser struct {
	ID          string `json:"id"`
	OrgID       string `json:"org_id,omitempty"`
	UserName    string `json:"userName"`
	DisplayName string `json:"displayName"`
	Name        *struct {
		Formatted string `json:"formatted"`
	} `json:"name"`
	Emails []scimValue `json:"emails"`
	Roles  []scimValue `json:"roles"`
	Active bool        `json:"active"`
	// Reason says why Active is false: LogoutOrgNotActive when the app is off for the person's org
	// or for everyone. Anything else, or none, means the person's own access ended.
	Reason string `json:"ky_reason"`
	// EventAt is when the event happened (EventCutoff).
	EventAt any `json:"ky_event_at"`
	Meta    *struct {
		Version string `json:"version"`
	} `json:"meta"`
}

// AdminAppRole is the app role in KyIdentity that makes its holder an administrator.
const AdminAppRole = "kymessage.admin"

// earliestEvent is 2020-01-01: no event is older.
const earliestEvent = 1577836800

// eventClockMargin is how many seconds KyIdentity's servers may differ: one dates the event, another
// the ID token.
const eventClockMargin = 10

// EventCutoff is up to which issue time an event ends sign-ins, in Unix seconds: ky_event_at plus
// eventClockMargin. It is 0 when ky_event_at is missing, no whole number, before earliestEvent or
// further in the future than clocks differ, and then the event counts for everything until now.
func EventCutoff(v any) int64 {
	at, ok := v.(float64)
	if !ok || at < earliestEvent || at != math.Trunc(at) || at > float64(time.Now().Add(syncauth.DefaultWindow).Unix()) {
		return 0
	}
	return int64(at) + eventClockMargin
}

type scimValue struct {
	Value   string `json:"value"`
	Primary bool   `json:"primary"`
}

// primaryValue is the value marked primary, else the first, else "".
func primaryValue(values []scimValue) string {
	for _, v := range values {
		if v.Primary {
			return v.Value
		}
	}
	if len(values) > 0 {
		return values[0].Value
	}
	return ""
}

var (
	// ErrSyncUnauthorized covers a missing secret or a failed signature, timestamp or event check.
	ErrSyncUnauthorized = errors.New("directory webhook not authenticated")
	// ErrSyncMalformed is an authenticated body that is not a usable SCIM User.
	ErrSyncMalformed = errors.New("directory webhook body is not a usable SCIM user")
	// ErrSyncUsernameConflict is an authenticated user whose username another account holds.
	ErrSyncUsernameConflict = errors.New("directory username is held by another KyMessages account")
	// ErrSyncOrgMismatch is an authenticated user whose org_id disagrees with the existing account.
	ErrSyncOrgMismatch = errors.New("directory user org_id does not match existing KyMessages account")
	// ErrSyncStaffOrgProtected is an org.deleted event targeting the configured staff organization.
	ErrSyncStaffOrgProtected = errors.New("staff organization cannot be deleted")
	// errNoSecret: the receiver has no key, so nothing can be verified.
	errNoSecret = errors.New("KY_KYIDENTITY_HMAC_SECRET is not set")
)

// revisionPattern matches KyIdentity's meta.version, W/"<n>": a per-user counter that rises on
// every change. -1 marks state resent after a KyIdentity restore.
var revisionPattern = regexp.MustCompile(`^W/"(-1|0|[1-9][0-9]{0,17})"$`)

// lockSync waits for the directory updates before this one, no longer than ctx.
func (k *KyIdentityClient) lockSync(ctx context.Context) (unlock func(), err error) {
	select {
	case k.syncSlot <- struct{}{}:
		return func() { <-k.syncSlot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Within is fn's error, or ctx's when fn is still running at its end: ending live connections and
// calls has waits of its own, and the sender of a delivery does not wait for them. fn uses ctx too,
// so what it writes stops there.
func Within(ctx context.Context, fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// aside bounds a record written beside a delivery. It outlives a sender that hung up, never the
// time the delivery has.
func aside(ctx context.Context) (context.Context, context.CancelFunc) {
	end := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	return context.WithDeadline(context.WithoutCancel(ctx), end)
}

// HandleSyncWebhook applies one signed directory event from KyIdentity. Superseded and
// duplicate events succeed without effect, so the sender's outbox stops retrying them. An
// acknowledged delivery is recorded under WebhookRecordKey; a refused one is only counted, in
// memory (Rejections). It ends with ctx. An error of the store or of ctx means that nothing was
// applied, or that only live connections were not told; store.ErrCommitUnknown alone leaves open
// what the database holds.
func (k *KyIdentityClient) HandleSyncWebhook(ctx context.Context, headers syncauth.Headers, body []byte) error {
	kind, err := k.applySyncWebhook(ctx, headers, body)
	switch {
	case err == nil:
		k.recordDelivery(ctx, kind)
	case errors.Is(err, ErrSyncUnauthorized), errors.Is(err, ErrSyncMalformed), errors.Is(err, ErrSyncUsernameConflict), errors.Is(err, ErrSyncOrgMismatch), errors.Is(err, ErrSyncStaffOrgProtected):
		k.reject(err)
	}
	return err
}

// auditUsernameConflict records a directory username another account holds; merging the two
// would hand that account to whoever KyIdentity names alike. The delivery is authenticated, so
// unlike other refusals it is logged and audited. keptUserID is the opaque local account ID
// whose username was kept on a rename conflict, if any.
func (k *KyIdentityClient) auditUsernameConflict(ctx context.Context, in DirectoryUser, keptUserID string) {
	details := fmt.Sprintf("subject=%q", in.ID)
	if keptUserID != "" {
		details += fmt.Sprintf(" user_id=%q", keptUserID)
	}
	log.Printf("[SSO] directory username conflict refused for %s: held by another KyMessages account", details)
	actx, cancel := aside(ctx)
	defer cancel()
	if err := k.store.Audit().LogAudit(actx, &store.AuditRecord{
		Action:   "sso.sync_conflict",
		Resource: recoveryclient.AuditSafe(in.ID),
		Details:  recoveryclient.AuditSafe(details),
	}); err != nil {
		log.Printf("[AUDIT] sso.sync_conflict not recorded: %s", store.LogError(err))
	}
}

func (k *KyIdentityClient) auditOrgMismatch(ctx context.Context, subject, expectedOrg, gotOrg string) {
	details := fmt.Sprintf("subject=%q expected=%q got=%q", subject, expectedOrg, gotOrg)
	log.Printf("[SSO] directory org_id mismatch refused: %s", details)
	actx, cancel := aside(ctx)
	defer cancel()
	if err := k.store.Audit().LogAudit(actx, &store.AuditRecord{
		Action:   "sso.org_mismatch",
		Resource: recoveryclient.AuditSafe(subject),
		Details:  recoveryclient.AuditSafe(details),
	}); err != nil {
		log.Printf("[AUDIT] sso.org_mismatch not recorded: %s", store.LogError(err))
	}
}

// applySyncWebhook verifies and applies one event and returns its signed type. The cause of
// ErrSyncUnauthorized stays reachable with errors.Is, so refusals can be told apart.
func (k *KyIdentityClient) applySyncWebhook(ctx context.Context, headers syncauth.Headers, body []byte) (string, error) {
	if k.config.KyIdentityHMACSecret == "" {
		return "", fmt.Errorf("%w: %w", ErrSyncUnauthorized, errNoSecret)
	}
	event, err := syncauth.Verify([]byte(k.config.KyIdentityHMACSecret), headers, body, syncauth.Options{})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSyncUnauthorized, err)
	}

	switch event.Type {
	case "org.suspended", "org.unsuspended", "org.resumed", "org.deleted":
		return event.Type, k.applyOrgLifecycle(ctx, event.Type, body)
	case "user.erased":
		return event.Type, k.applyErasure(ctx, body)
	}

	var user DirectoryUser
	if err := json.Unmarshal(body, &user); err != nil || user.ID == "" || user.Meta == nil {
		return "", ErrSyncMalformed
	}
	match := revisionPattern.FindStringSubmatch(user.Meta.Version)
	if match == nil {
		return "", ErrSyncMalformed
	}
	orgID, err := DirectoryOrg(body, k.tenancy)
	if err != nil {
		return event.Type, err
	}
	revision, _ := strconv.ParseInt(match[1], 10, 64)
	ev := store.DirectoryEvent{ID: event.ID, Revision: revision, Until: EventCutoff(user.EventAt)}

	unlock, err := k.lockSync(ctx)
	if err != nil {
		return event.Type, err
	}
	defer unlock()
	err = k.applyDirectoryEvent(ctx, event.Type, user, orgID, ev)
	if errors.Is(err, store.ErrSubjectHasAccount) {
		// A sign-in, or a delivery on another replica, created the account after this event looked for
		// it, and nothing was written. The repeat finds it, so its sessions don't wait for a redelivery.
		err = k.applyDirectoryEvent(ctx, event.Type, user, orgID, ev)
	}
	return event.Type, err
}

func (k *KyIdentityClient) applyDirectoryEvent(ctx context.Context, kind string, user DirectoryUser, orgID string, ev store.DirectoryEvent) error {
	switch kind {
	case "user.created", "user.updated":
		return k.upsertDirectoryUser(ctx, user, ev)
	case "user.mfa_reset":
		existing, err := k.store.Users().GetUserBySSO(ctx, "kyidentity", user.ID)
		if errors.Is(err, store.ErrNotFound) {
			existing, err = &store.User{SSOProvider: "kyidentity", SSOSubject: user.ID, OrgID: orgID}, nil
		}
		if err != nil {
			return err
		}
		if k.tenancy.IsMultiTenant() && existing.ID != "" && existing.OrgID != orgID {
			k.auditOrgMismatch(ctx, user.ID, existing.OrgID, orgID)
			return ErrSyncOrgMismatch
		}
		applied, err := k.store.Users().ResetDirectoryMFA(ctx, existing, k.EffectiveIssuer(), ev)
		if err != nil {
			return err
		}
		return k.endLive(ctx, existing.ID, applied)
	case "user.deleted":
		existing, err := k.store.Users().GetUserBySSO(ctx, "kyidentity", user.ID)
		if errors.Is(err, store.ErrNotFound) {
			return k.recordWithoutAccount(ctx, user.ID, orgID, ev)
		}
		if err != nil {
			return err
		}
		if k.tenancy.IsMultiTenant() && existing.ID != "" && existing.OrgID != orgID {
			k.auditOrgMismatch(ctx, user.ID, existing.OrgID, orgID)
			return ErrSyncOrgMismatch
		}
		applied, err := k.store.Users().DeleteDirectoryUser(ctx, existing, k.EffectiveIssuer(), ev)
		if err != nil {
			return err
		}
		return k.endLive(ctx, existing.ID, applied)
	}
	return nil // other event types (groups) are not for this product
}

// recordWithoutAccount records an event that takes access from a person without an account: an older
// creation delivered later cannot bring the account into existence, and neither can a sign-in under
// way.
func (k *KyIdentityClient) recordWithoutAccount(ctx context.Context, subject, orgID string, ev store.DirectoryEvent) error {
	if !k.tenancy.IsMultiTenant() {
		orgID = "" // as single-mode accounts
	}
	_, err := k.store.Users().FenceDirectorySubject(ctx, &store.User{SSOProvider: "kyidentity", SSOSubject: subject, OrgID: orgID}, k.EffectiveIssuer(), ev)
	return err
}

// endLive ends a user's live connections after the commit that ended their access, or only checks
// them when this event applied nothing (onUserCheck). Access itself, bot tokens included, ended in
// that commit: what is missed here closes at the socket sweep.
func (k *KyIdentityClient) endLive(ctx context.Context, userID string, applied bool) error {
	end := k.onUserCheck
	if applied {
		end = k.onUserEnded
	}
	if userID == "" || end == nil {
		return nil
	}
	return Within(ctx, func() error { return end(ctx, userID) })
}

// applyErasure deletes the data of one person who used Delete everything (multi mode). The body
// is the bare inactive SCIM user with org_id. Every accepted subject gets a permanent fence,
// including one never held here. A known different-org binding is acknowledged without change;
// repeated deliveries reuse the same fence and durable cleanup targets.
// Single mode acknowledges it unchanged, as before.
func (k *KyIdentityClient) applyErasure(ctx context.Context, body []byte) error {
	if !k.tenancy.IsMultiTenant() {
		return nil
	}
	var in struct {
		ID    string `json:"id"`
		OrgID string `json:"org_id"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.ID == "" || !config.IsCanonicalUUID(strings.TrimSpace(in.OrgID)) {
		return ErrSyncMalformed
	}
	begun, err := k.eraseSubject(ctx, in.ID, strings.TrimSpace(in.OrgID))
	if err != nil || k.finishErasure == nil {
		return err
	}
	// Without lockSync: many batches must not hold up other directory changes. What is left at the
	// deadline goes on by itself, and KyIdentity asks again until nothing is.
	for _, id := range begun {
		if err := Within(ctx, func() error { return k.finishErasure(ctx, id) }); err != nil {
			return err
		}
	}
	return nil
}

// eraseSubject erases sub's data if this install holds sub in orgID (user.erased, and the
// erased list re-read by tenancy sync).
func (k *KyIdentityClient) eraseSubject(ctx context.Context, sub, orgID string) (begun []string, err error) {
	if sub == "" || len(sub) > 255 || !config.IsCanonicalUUID(orgID) {
		return nil, ErrSyncMalformed
	}
	unlock, err := k.lockSync(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Persist the subject fence even when no account was held, before discovering targets.
	// Account creation and this transition serialize in PostgreSQL; SQLite has one writer.
	if err = k.store.Chat().RememberErasedSubject(ctx, sub, orgID); err != nil {
		if errors.Is(err, store.ErrErasureOrgMismatch) {
			k.auditOrgMismatch(ctx, sub, "", orgID)
			return nil, nil
		}
		return nil, err
	}
	// Every local account the subject ever had: the current row, and any whose row went
	// (user.deleted first, a repeat, or a recreation under a new ID).
	var targets []*store.User
	user, err := k.store.Users().GetUserBySSO(ctx, "kyidentity", sub)
	if err == nil {
		targets = append(targets, user)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	past, err := k.store.Chat().ErasureTargets(ctx, "kyidentity", sub)
	if err != nil {
		return nil, err
	}
	for _, p := range past {
		if user == nil || p.ID != user.ID {
			targets = append(targets, p)
		}
	}
	if k.onUserErased == nil && len(targets) > 0 {
		return nil, errors.New("sso: user.erased has no handler")
	}
	for _, t := range targets {
		if t.OrgID != orgID {
			k.auditOrgMismatch(ctx, sub, t.OrgID, orgID)
			continue
		}
		if err := Within(ctx, func() error { return k.onUserErased(ctx, t) }); err != nil {
			return nil, err
		}
		begun = append(begun, t.ID)
	}
	return begun, nil
}

func (k *KyIdentityClient) applyOrgLifecycle(ctx context.Context, eventType string, body []byte) error {
	if !k.tenancy.IsMultiTenant() {
		return nil
	}
	var payload struct {
		ID       string `json:"id"`
		OrgID    string `json:"org_id"`
		Revision int64  `json:"revision"` // KyIdentity's per-org lifecycle counter
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Revision <= 0 {
		return ErrSyncMalformed
	}
	orgID := strings.TrimSpace(payload.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(payload.ID)
	}
	if !config.IsCanonicalUUID(orgID) {
		return ErrSyncMalformed
	}
	if eventType == "org.deleted" && k.tenancy.StaffOrgID != "" && orgID == k.tenancy.StaffOrgID {
		k.auditSync(ctx, "tenancy.staff_org_delete_refused", orgID, "")
		return ErrSyncStaffOrgProtected
	}
	if _, err := k.store.Chat().EnsureTenant(ctx, orgID); err != nil {
		return err
	}
	var nextStatus string
	switch eventType {
	case "org.suspended":
		nextStatus = store.TenantStatusSuspended
	case "org.unsuspended", "org.resumed":
		nextStatus = store.TenantStatusActive
	case "org.deleted":
		nextStatus = store.TenantStatusDeleted
	default:
		return nil
	}
	if _, err := k.store.Chat().ApplyTenantLifecycle(ctx, orgID, nextStatus, payload.Revision); err != nil {
		return err
	}
	// Revoke from the resulting state, so a retry of a delivery that died mid-revocation, or a
	// stale event, still leaves an inactive org with nothing running.
	tenant, err := k.store.Chat().GetTenant(ctx, orgID)
	if err != nil {
		return err
	}
	if tenant.Status != store.TenantStatusActive {
		// Every member is swept, then the delivery fails if anything did, so KyIdentity
		// redelivers and the retry sweeps what is left.
		return Within(ctx, func() error { return k.finishRevocation(ctx, orgID) })
	}
	return nil
}

// directoryProfile is existing with what the event in says. An empty role keeps the stored one.
func directoryProfile(existing *store.User, in DirectoryUser, email, displayName, role, status string) *store.User {
	updated := *existing
	updated.Username, updated.Email, updated.DisplayName, updated.Role, updated.Status = in.UserName, email, displayName, role, status
	if status == store.UserPaused {
		// The role waits for the update that lifts the pause, where a change revokes as usual: one
		// that only comes and goes with the app must not.
		updated.Role = ""
	}
	if in.UserName != "" {
		return &updated
	}
	// A removal without the profile.
	updated.Username = existing.Username
	updated.DisplayName = cmp.Or(displayName, existing.DisplayName)
	switch status {
	case store.UserPaused:
		updated.Email = cmp.Or(email, existing.Email)
	case "inactive":
		// KyIdentity may give the name to somebody else; what the person wrote still shows one.
		updated.Username = store.RemovedUsername(existing.ID)
		if updated.DisplayName == "" && existing.Username != updated.Username {
			updated.DisplayName = existing.Username
		}
	}
	return &updated
}

func (k *KyIdentityClient) upsertDirectoryUser(ctx context.Context, in DirectoryUser, ev store.DirectoryEvent) error {
	// KyIdentity sends this app's roles when it defines any, else the user's global role.
	orgID := strings.TrimSpace(in.OrgID)
	if k.tenancy.IsMultiTenant() {
		if !config.IsCanonicalUUID(orgID) {
			return ErrSyncMalformed
		}
		if _, err := k.store.Chat().EnsureTenant(ctx, orgID); err != nil {
			return err
		}
	}
	role := "user"
	if k.tenancy.IsMultiTenant() {
		role = "" // each sign-in decides it
	} else if slices.ContainsFunc(in.Roles, func(r scimValue) bool { return r.Value == "admin" }) {
		// Wherever it stands: KyIdentity sorts the roles by name and marks the first as primary.
		role = "admin"
	}
	status := "inactive"
	if in.Active {
		status = "active"
	} else if in.Reason == LogoutOrgNotActive {
		status = store.UserPaused
	}
	email := primaryValue(in.Emails)
	displayName := in.DisplayName
	if displayName == "" && in.Name != nil {
		displayName = in.Name.Formatted
	}

	existing, err := k.store.Users().GetUserBySSO(ctx, "kyidentity", in.ID)
	if errors.Is(err, store.ErrNotFound) {
		if status != "active" { // whoever has the name here, a removal is not refused for it
			return k.recordWithoutAccount(ctx, in.ID, orgID, ev)
		}
		newUser := &store.User{
			ID: fmt.Sprintf("usr_%s", crypto.RandomHex(12)), Username: in.UserName, Email: email,
			DisplayName: displayName, Role: cmp.Or(role, "user"), Status: status, SSOProvider: "kyidentity", SSOSubject: in.ID,
		}
		if k.tenancy.IsMultiTenant() {
			newUser.OrgID = orgID
		}
		_, err := k.store.Users().CreateDirectoryUser(ctx, newUser, ev)
		if errors.Is(err, store.ErrUsernameTaken) {
			k.auditUsernameConflict(ctx, in, "")
			return fmt.Errorf("%w: %q", ErrSyncUsernameConflict, in.UserName)
		}
		return err
	}
	if err != nil {
		return err
	}
	if k.tenancy.IsMultiTenant() && existing.OrgID != orgID {
		k.auditOrgMismatch(ctx, in.ID, existing.OrgID, orgID)
		return fmt.Errorf("%w: subject %q", ErrSyncOrgMismatch, in.ID)
	}
	updated := directoryProfile(existing, in, email, displayName, role, status)
	// A role or status change ends the user's sessions in the same transaction as the profile
	// and the event ID, so a failure leaves the event to be redelivered (store.ApplyDirectoryProfile).
	applied, revoked, err := k.store.Users().ApplyDirectoryProfile(ctx, updated, ev)
	if errors.Is(err, store.ErrUsernameTaken) {
		// Refuse only the rename: the same event may deactivate or downgrade, which must land.
		// The failed write rolled back with its event ID, so it applies again under the stored name,
		// read once more: somebody may have taken over the one read above.
		if existing, err = k.store.Users().GetUserBySSO(ctx, "kyidentity", in.ID); err != nil {
			return err
		}
		freed := existing.Username == store.RemovedUsername(existing.ID)
		if !freed || status == "active" { // the old name of somebody switched off is no conflict
			k.auditUsernameConflict(ctx, in, existing.ID)
		}
		if freed && status == "active" { // nobody is in use under that name; they stay switched off
			return fmt.Errorf("%w: %q", ErrSyncUsernameConflict, in.UserName)
		}
		updated = directoryProfile(existing, in, email, displayName, role, status)
		updated.Username = existing.Username
		if freed && updated.DisplayName == "" {
			updated.DisplayName = cmp.Or(existing.DisplayName, in.UserName)
		}
		applied, revoked, err = k.store.Users().ApplyDirectoryProfile(ctx, updated, ev)
	}
	if err != nil {
		return err
	}
	if status == store.UserPaused && !revoked && k.onUserAppOff != nil {
		return Within(ctx, func() error { return k.onUserAppOff(ctx, existing.ID) }) // a repeat too
	}
	if revoked || !applied {
		return k.endLive(ctx, existing.ID, applied)
	}
	return nil
}

// SuiteDirectory returns a client for KyIdentity's suite directory using this app's own OAuth
// client credentials, or nil when KyIdentity is not configured.
func (k *KyIdentityClient) SuiteDirectory() (*suitedir.Client, error) {
	if m := k.config.Installer; m != nil && m.IssuerURL != "" {
		secret, err := applysetup.Secret(m.ClientSecretFile)
		if err != nil {
			return nil, err
		}
		return &suitedir.Client{Issuer: m.IssuerURL, ClientID: m.ClientID, ClientSecret: secret}, nil
	}
	if !k.config.Enabled || k.config.KyIdentityIssuer == "" {
		return nil, nil
	}
	return &suitedir.Client{
		Issuer:       k.config.KyIdentityIssuer,
		ClientID:     k.config.KyIdentityClientID,
		ClientSecret: k.config.KyIdentitySecret,
	}, nil
}

// EffectiveIssuer returns the canonical KyIdentity issuer URL configured for this server, by the
// same installer-first rule as SuiteDirectory.
func (k *KyIdentityClient) EffectiveIssuer() string {
	if m := k.config.Installer; m != nil && m.IssuerURL != "" {
		return strings.TrimRight(strings.TrimSpace(m.IssuerURL), "/")
	}
	if !k.config.Enabled {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(k.config.KyIdentityIssuer), "/")
}

// EffectiveClientID is the OAuth client ID this server signs in with, by the same installer-first rule.
func (k *KyIdentityClient) EffectiveClientID() string {
	if m := k.config.Installer; m != nil && m.ClientID != "" {
		return strings.TrimSpace(m.ClientID)
	}
	return strings.TrimSpace(k.config.KyIdentityClientID)
}

// Owned runtime credentials are private target references; missing files fail closed.
func (k *KyIdentityClient) currentFlow(ctx context.Context) (*oauthFlow, error) {
	if k.config.Installer == nil {
		return k.flow, nil
	}
	managed := k.config.Installer
	secret, err := applysetup.Secret(managed.ClientSecretFile)
	if err != nil {
		return nil, err
	}
	return newOAuthFlow(managed.IssuerURL, managed.ClientID, secret), nil
}
