package store

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"errors"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// ErrInvalidInput indicates a caller supplied invalid store arguments.
var ErrInvalidInput = errors.New("invalid input")

// ValidNotifyMode reports whether mode is a recognized room notification mode.
func ValidNotifyMode(mode string) bool {
	switch mode {
	case NotifyModeAll, NotifyModeMentions, NotifyModeMute:
		return true
	default:
		return false
	}
}

// UpdateRoomNotifyMode updates a member's notification preference for a room.
func (c *chatStore) UpdateRoomNotifyMode(ctx context.Context, tenantID, roomID, userID, mode string) error {
	tenantID = normalizeTenant(tenantID)
	if !ValidNotifyMode(mode) {
		return ErrInvalidInput
	}
	res, err := c.store.db.ExecContext(ctx, c.store.rebind(`
		UPDATE room_members
		SET notify_mode = ?
		WHERE tenant_id = ? AND room_id = ? AND user_id = ?
	`), mode, tenantID, roomID, userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpsertPushSubscription stores or updates a Web Push subscription owned by (sub.TenantID, sub.UserID),
// enforcing maxPerUser by evicting the oldest subscriptions for that user when the cap is exceeded.
// Ownership changes require the existing subscription keys; mismatches return ErrInvalidInput.
// It first locks the caller's session row (sessionHash), so it serializes with grant revocation:
// a session revoked first gets ErrNotFound, and a revocation that comes after deletes the row.
func (c *chatStore) UpsertPushSubscription(ctx context.Context, sessionHash string, sub *PushSubscription, maxPerUser int) (*PushSubscription, error) {
	if sub == nil || sessionHash == "" || sub.UserID == "" || sub.Endpoint == "" || sub.P256DH == "" || sub.AuthSecret == "" {
		return nil, ErrInvalidInput
	}
	tenantID := normalizeTenant(sub.TenantID)
	now := nowMilli()
	ua := sub.UserAgent
	if len(ua) > 255 { // cut on a character boundary: PostgreSQL refuses invalid UTF-8
		n := 255
		for n > 0 && !utf8.RuneStart(ua[n]) {
			n--
		}
		ua = ua[:n]
	}

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Logout locks user then session. Take the same order before the push INSERT's user
	// foreign-key check, otherwise registration and SID logout can deadlock each other.
	if err := oneRow(tx.ExecContext(ctx, c.store.rebind(`UPDATE users SET id = id WHERE id = ? AND status = 'active'`), sub.UserID)); err != nil {
		return nil, err
	}
	live, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE sessions SET token_hash = token_hash
		WHERE token_hash = ? AND user_id = ?
	`), sessionHash, sub.UserID)
	if err != nil {
		return nil, err
	}
	if n, err := live.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, ErrNotFound
	}

	var sid string
	if err := tx.QueryRowContext(ctx, c.store.rebind("SELECT sso_sid FROM sessions WHERE token_hash = ?"), sessionHash).Scan(&sid); err != nil {
		return nil, err
	}
	var existingID, existingTenant, existingUser, existingP256DH, existingAuth string
	var existingUsed int64
	lookup := `
		SELECT id, tenant_id, user_id, p256dh, auth_secret, last_used_at
		FROM push_subscriptions
		WHERE endpoint = ?
	`
	if c.store.driver == "postgres" {
		lookup += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, c.store.rebind(lookup), sub.Endpoint).Scan(
		&existingID, &existingTenant, &existingUser, &existingP256DH, &existingAuth, &existingUsed)

	out := &PushSubscription{
		TenantID:   tenantID,
		UserID:     sub.UserID,
		Endpoint:   sub.Endpoint,
		P256DH:     sub.P256DH,
		AuthSecret: sub.AuthSecret,
		UserAgent:  ua,
	}

	switch {
	case err == nil && existingTenant == tenantID && existingUser == sub.UserID:
		// Re-registration refreshes created_at, so the per-user cap evicts abandoned browsers
		// before one that keeps coming back.
		out.ID = existingID
		out.CreatedAt = now
		out.LastUsedAt = existingUsed
		sealed, err := c.store.sealPushAuth(out.ID, out.AuthSecret)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			UPDATE push_subscriptions
			SET p256dh = ?, auth_secret = ?, user_agent = ?, created_at = ?, sso_sid = ?
			WHERE id = ?
		`), out.P256DH, sealed, out.UserAgent, out.CreatedAt, sid, out.ID); err != nil {
			return nil, err
		}
	case err == nil || errors.Is(err, sql.ErrNoRows):
		// Transfer endpoint ownership atomically when a shared browser switches accounts:
		// delete the prior owner's row and insert a fresh ID so in-flight delivery handles
		// for the previous owner cannot touch the new owner's subscription.
		if err == nil {
			// Only a transfer needs the old secret; a same-owner refresh must heal a damaged row.
			opened, oerr := c.store.openPushAuth(existingID, existingAuth)
			if oerr != nil || !samePushKey(opened, sub.AuthSecret) || !samePushKey(existingP256DH, sub.P256DH) {
				return nil, ErrInvalidInput
			}
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				DELETE FROM push_subscriptions WHERE id = ?
			`), existingID); err != nil {
				return nil, err
			}
		}
		out.ID = "ps_" + uuid.Must(uuid.NewV7()).String()
		out.CreatedAt = now
		out.LastUsedAt = 0
		sealed, err := c.store.sealPushAuth(out.ID, out.AuthSecret)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			INSERT INTO push_subscriptions
				(id, tenant_id, user_id, endpoint, p256dh, auth_secret, user_agent, created_at, last_used_at, sso_sid)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
		`), out.ID, out.TenantID, out.UserID, out.Endpoint, out.P256DH, sealed, out.UserAgent, out.CreatedAt, sid); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}

	if maxPerUser > 0 {
		rows, err := tx.QueryContext(ctx, c.store.rebind(`
			SELECT id FROM push_subscriptions
			WHERE tenant_id = ? AND user_id = ?
			ORDER BY created_at DESC, id DESC
		`), tenantID, sub.UserID)
		if err != nil {
			return nil, err
		}
		var allIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			allIDs = append(allIDs, id)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(allIDs) > maxPerUser {
			for _, staleID := range allIDs[maxPerUser:] {
				if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM push_subscriptions WHERE id = ?`), staleID); err != nil {
					return nil, err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	c.store.hasPushSubs.Store(1)
	c.store.pushSubsCheckedAt.Store(time.Now().UnixNano())
	return out, nil
}

// Compare decoded keys so padded and unpadded browser encodings are equivalent.
func samePushKey(a, b string) bool {
	x, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(a), "="))
	if err != nil {
		return false
	}
	y, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(b), "="))
	return err == nil && hmac.Equal(x, y)
}

// ListPushSubscriptions returns all push subscriptions owned by (tenantID, userID).
func (c *chatStore) ListPushSubscriptions(ctx context.Context, tenantID, userID string) ([]*PushSubscription, error) {
	tenantID = normalizeTenant(tenantID)
	rows, err := c.store.readDB.QueryContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, user_id, endpoint, p256dh, auth_secret, user_agent, created_at, last_used_at
		FROM push_subscriptions
		WHERE tenant_id = ? AND user_id = ?
		ORDER BY created_at DESC
	`), tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return c.store.scanPushSubscriptions(rows)
}

// ListPushRecipients loads the push subscriptions of those userIDs who are, right now, members
// of roomID with an active human account. It reads the primary: a lagging replica could still
// list a removed member or a deactivated account and leak them a preview.
func (c *chatStore) ListPushRecipients(ctx context.Context, tenantID, roomID string, userIDs []string) ([]*PushSubscription, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	tenantID = normalizeTenant(tenantID)
	placeholders := strings.Repeat("?,", len(userIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, 2+len(userIDs))
	args = append(args, roomID, tenantID)
	for _, uid := range userIDs {
		args = append(args, uid)
	}
	q := c.store.rebind(`
		SELECT ps.id, ps.tenant_id, ps.user_id, ps.endpoint, ps.p256dh, ps.auth_secret, ps.user_agent, ps.created_at, ps.last_used_at
		FROM push_subscriptions ps
		INNER JOIN users u ON u.id = ps.user_id
		INNER JOIN tenants t ON t.id = ps.tenant_id
		INNER JOIN room_members rm ON rm.tenant_id = ps.tenant_id AND rm.room_id = ? AND rm.user_id = ps.user_id
		WHERE ps.tenant_id = ? AND ps.user_id IN (` + placeholders + `) AND u.status = 'active' AND u.role <> 'bot' AND t.status = 'active'
		ORDER BY ps.created_at DESC
	`)
	rows, err := c.store.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return c.store.scanPushSubscriptions(rows)
}

const (
	pushSubsEmptyCacheTTL    = 10 * time.Second
	pushSubsNonEmptyCacheTTL = 60 * time.Second
	pushTouchMinIntervalMs   = int64(time.Hour / time.Millisecond)
)

// HasPushSubscriptions reports whether push_subscriptions holds at least one row, using a
// short-TTL atomic cache so message sends make zero DB queries when no subscriptions exist.
func (c *chatStore) HasPushSubscriptions(ctx context.Context) (bool, error) {
	now := time.Now().UnixNano()
	state := c.store.hasPushSubs.Load()
	checked := c.store.pushSubsCheckedAt.Load()
	if state == 0 && now-checked < int64(pushSubsEmptyCacheTTL) {
		return false, nil
	}
	if state == 1 && now-checked < int64(pushSubsNonEmptyCacheTTL) {
		return true, nil
	}
	var exists bool
	if err := c.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM push_subscriptions)`).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		c.store.hasPushSubs.Store(1)
	} else {
		c.store.hasPushSubs.Store(0)
	}
	c.store.pushSubsCheckedAt.Store(now)
	return exists, nil
}

// ListRoomPushTargets loads the room metadata and every eligible active-member push
// subscription for roomID (excluding excludeUserID, bots, and muted members) in a single
// primary query, enforcing the same org-serving and pending-revocation checks as GetTenant.
func (c *chatStore) ListRoomPushTargets(ctx context.Context, tenantID, roomID, excludeUserID string) (*RoomPushTargets, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`
		SELECT r.id, r.kind, r.name,
		       ps.id, ps.tenant_id, ps.user_id, ps.endpoint, ps.p256dh, ps.auth_secret, ps.user_agent, ps.created_at, ps.last_used_at,
		       rm.notify_mode, u.username,
		       t.status, t.lifecycle_revision,
		       CASE WHEN p.tenant_id IS NOT NULL THEN 1 ELSE 0 END,
		       COALESCE(d.status, ''), COALESCE(d.enabled, 0), COALESCE(d.valid, 0), COALESCE(d.revision, 0),
		       CASE WHEN d.tenant_id IS NOT NULL THEN 1 ELSE 0 END,
		       COALESCE((SELECT value FROM server_settings WHERE key = 'tenancy.mode'), ''),
		       COALESCE((SELECT value FROM server_settings WHERE key = 'tenancy.staff_org_id'), ''),
		       CASE
		           WHEN d.tenant_id IS NULL THEN 0
		           WHEN d.home_region IN (SELECT cell FROM served_cells) THEN 1
		           WHEN NOT EXISTS (SELECT 1 FROM served_cells) THEN 1
		           ELSE 0
		       END
		FROM push_subscriptions ps
		INNER JOIN room_members rm ON rm.tenant_id = ps.tenant_id AND rm.room_id = ? AND rm.user_id = ps.user_id
		INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
		INNER JOIN users u ON u.id = ps.user_id
		INNER JOIN tenants t ON t.id = ps.tenant_id
		LEFT JOIN tenant_directory d ON d.tenant_id = t.id
		LEFT JOIN tenant_pending_revocations p ON p.tenant_id = t.id
		WHERE ps.tenant_id = ?
		  AND ps.user_id <> ?
		  AND rm.role <> 'bot'
		  AND rm.notify_mode <> 'mute'
		  AND u.status = 'active'
		  AND u.role <> 'bot'
		  AND t.status = 'active'
		ORDER BY ps.created_at DESC
	`)
	rows, err := c.store.db.QueryContext(ctx, q, roomID, tenantID, excludeUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out *RoomPushTargets
	checkedTenant := false
	for rows.Next() {
		var room Room
		var sub PushSubscription
		var notifyMode, username string
		var tStatus, dirStatus, tenancyMode, staffOrgID string
		var lifecycleRev, dirRev int64
		var pendingRev, dirEnabled, dirValid, hasDir, cellServedInt int
		if err := rows.Scan(
			&room.ID, &room.Kind, &room.Name,
			&sub.ID, &sub.TenantID, &sub.UserID, &sub.Endpoint,
			&sub.P256DH, &sub.AuthSecret, &sub.UserAgent, &sub.CreatedAt, &sub.LastUsedAt,
			&notifyMode, &username,
			&tStatus, &lifecycleRev, &pendingRev,
			&dirStatus, &dirEnabled, &dirValid, &dirRev, &hasDir,
			&tenancyMode, &staffOrgID, &cellServedInt,
		); err != nil {
			return nil, err
		}
		if !checkedTenant {
			checkedTenant = true
			effStatus, dirReady := evalTenantStatus(
				tenantID, tStatus, lifecycleRev, pendingRev != 0, hasDir != 0,
				dirStatus, dirEnabled != 0, dirValid != 0, dirRev,
				tenancyMode, staffOrgID, cellServedInt != 0,
			)
			if effStatus != TenantStatusActive || (tenancyMode == "multi" && !dirReady) {
				return nil, nil
			}
			room.TenantID = tenantID
			out = &RoomPushTargets{Room: room}
		}
		auth, err := c.store.openPushAuth(sub.ID, sub.AuthSecret)
		if err != nil {
			log.Printf("[PUSH] skipping subscription %s: %v", sub.ID, err)
			continue
		}
		sub.AuthSecret = auth
		out.Targets = append(out.Targets, RoomPushTarget{
			Subscription: &sub,
			Username:     username,
			NotifyMode:   notifyMode,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeletePushSubscriptionByEndpoint removes one push subscription owned by (tenantID, userID).
func (c *chatStore) DeletePushSubscriptionByEndpoint(ctx context.Context, tenantID, userID, endpoint string) error {
	tenantID = normalizeTenant(tenantID)
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`
		DELETE FROM push_subscriptions
		WHERE tenant_id = ? AND user_id = ? AND endpoint = ?
	`), tenantID, userID, endpoint)
	if err == nil {
		c.store.hasPushSubs.Store(-1)
	}
	return err
}

// DeletePushSubscriptionByID removes one push subscription by ID owned by (tenantID, userID).
func (c *chatStore) DeletePushSubscriptionByID(ctx context.Context, tenantID, userID, id string) error {
	tenantID = normalizeTenant(tenantID)
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`
		DELETE FROM push_subscriptions
		WHERE tenant_id = ? AND user_id = ? AND id = ?
	`), tenantID, userID, id)
	if err == nil {
		c.store.hasPushSubs.Store(-1)
	}
	return err
}

// DeletePushSubscriptionInternal removes a subscription by ID (used when a push service returns 404/410).
func (c *chatStore) DeletePushSubscriptionInternal(ctx context.Context, id string) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`DELETE FROM push_subscriptions WHERE id = ?`), id)
	if err == nil {
		c.store.hasPushSubs.Store(-1)
	}
	return err
}

// TouchPushSubscription records the last successful delivery time (Unix milliseconds),
// throttled so a busy subscription writes at most once per hour.
func (c *chatStore) TouchPushSubscription(ctx context.Context, id string, usedAt int64) error {
	cutoff := usedAt - pushTouchMinIntervalMs
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`
		UPDATE push_subscriptions SET last_used_at = ?
		WHERE id = ? AND (last_used_at = 0 OR last_used_at <= ?)
	`), usedAt, id, cutoff)
	return err
}

func (s *SQLStore) scanPushSubscriptions(rows *sql.Rows) ([]*PushSubscription, error) {
	var out []*PushSubscription
	for rows.Next() {
		var sub PushSubscription
		if err := rows.Scan(
			&sub.ID, &sub.TenantID, &sub.UserID, &sub.Endpoint,
			&sub.P256DH, &sub.AuthSecret, &sub.UserAgent, &sub.CreatedAt, &sub.LastUsedAt,
		); err != nil {
			return nil, err
		}
		auth, err := s.openPushAuth(sub.ID, sub.AuthSecret)
		if err != nil { // one unreadable row must not silence everyone else's pushes
			log.Printf("[PUSH] skipping subscription %s: %v", sub.ID, err)
			continue
		}
		sub.AuthSecret = auth
		out = append(out, &sub)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
