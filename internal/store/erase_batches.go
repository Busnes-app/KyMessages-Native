package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"time"
)

// erasingMessage is when the erasure of a message's sender began while its batches have not reached
// the message's room, else NULL; the message is then shown as the tombstone it becomes
// (hideErasing). erasingMessageM is the same for a query that calls the table m.
const erasingMessage = `(SELECT er.created_at FROM user_erasure_rooms er WHERE er.actor_id = messages.sender_id AND er.room_id = messages.room_id)`
const erasingMessageM = `(SELECT er.created_at FROM user_erasure_rooms er WHERE er.actor_id = m.sender_id AND er.room_id = m.room_id)`

// notErasingUploader leaves out the attachments of an erasure that still has some to delete.
const notErasingUploader = ` AND NOT EXISTS (SELECT 1 FROM user_erasure_rooms er WHERE er.actor_id = attachments.uploader_id AND er.room_id = '')`

func (m *Message) hideErasing(since sql.NullInt64) {
	if !since.Valid {
		return
	}
	m.Body, m.OriginalBody, m.SenderName = "", "", ""
	if m.DeletedAt == nil {
		m.DeletedAt = &since.Int64
	}
}

// EraseUser is a whole erasure in one call: BeginErasure, then EraseNext until nothing is left.
func (c *chatStore) EraseUser(ctx context.Context, tenantID string, user *User) ([]BlobRef, error) {
	refs, err := c.BeginErasure(ctx, tenantID, user)
	for open := true; err == nil && open; {
		var more []BlobRef
		more, open, err = c.EraseNext(ctx, user.ID)
		refs = append(refs, more...)
	}
	return refs, err
}

// BeginErasure is the short first step, one transaction: the account and every row of the user in
// tenantID go, except what can be many (messages, reactions, attachments). That is listed in
// user_erasure_rooms for EraseNext, and from this commit reads treat it as deleted. It keeps the
// subject mapping so a repeat finds the user again, starts durable completion tracking, and
// returns the blobs of retained files it queued. It is idempotent and needs no account row: a
// repeat keeps the list and its progress, or finds that nothing is left.
func (c *chatStore) BeginErasure(ctx context.Context, tenantID string, user *User) ([]BlobRef, error) {
	userID := user.ID
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := c.lockAttachmentQuotaTx(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	// A purged org kept nothing to erase; recreating its erasure state would outlive the purge.
	if purged, err := c.tenantPurgedTx(ctx, tx, tenantID); err != nil || purged {
		return nil, err
	}
	if err := rememberSubject(ctx, c.store, tx, &User{ID: userID, OrgID: tenantID, SSOProvider: user.SSOProvider, SSOSubject: user.SSOSubject}); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO user_erasure_state (user_id, tenant_id) VALUES (?, ?) ON CONFLICT (user_id) DO NOTHING`), userID, tenantID); err != nil {
		return nil, err
	}
	if err := c.rememberErasureActors(ctx, tx, tenantID, userID); err != nil {
		return nil, err
	}
	if err := c.handoverErasureRooms(ctx, tx, tenantID, userID); err != nil {
		return nil, err
	}
	actors, err := c.erasureActors(ctx, tx, tenantID, userID)
	if err != nil {
		return nil, err
	}
	var started bool
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM user_erasure_rooms WHERE owner_user_id = ?) OR EXISTS (SELECT 1 FROM user_erasure_state WHERE user_id = ? AND rows_erased_at IS NOT NULL)`), userID, userID).Scan(&started); err != nil {
		return nil, err
	}
	for _, actorID := range actors { // before any membership goes: it decides which rooms go whole
		if started {
			break
		}
		if err := c.listErasureRoomsTx(ctx, tx, tenantID, actorID, userID); err != nil {
			return nil, err
		}
	}
	var late []BlobRef
	for _, actorID := range actors {
		refs, err := c.eraseActorTx(ctx, tx, tenantID, actorID, userID)
		if err != nil {
			return nil, err
		}
		late = append(late, refs...)
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM agents WHERE owner_user_id = ? AND user_id IN (SELECT user_id FROM user_erasure_actors WHERE owner_user_id = ? AND tenant_id = ?)`), userID, userID, tenantID); err != nil {
		return nil, err
	}
	return late, tx.Commit()
}

func (c *chatStore) eraseActorTx(ctx context.Context, tx *sql.Tx, tenantID, userID, ownerID string) ([]BlobRef, error) {
	// Guests can still be in a call of a meeting room that goes whole: it ends as in CloseMeeting,
	// and first, while the call still has the address its people use.
	if err := c.endRoomCallsTx(ctx, tx, nowMilli(), tenantID, `SELECT room_id FROM user_erasure_rooms WHERE actor_id = ? AND whole = 1`, userID); err != nil {
		return nil, err
	}
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.user_id=?`, tenantID, userID); err != nil {
		return nil, err
	}
	// Rooms the actor was handed a token for stay queued for retirement; the record naming them
	// goes now, so the queued room keeps its server.
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server)
 SELECT tenant_id,livekit_room,'','',MAX(sfu_server) FROM call_issued_rooms WHERE tenant_id=? AND user_id=? GROUP BY tenant_id,livekit_room
 ON CONFLICT (tenant_id,livekit_room,peer_id) DO UPDATE SET sfu_server=excluded.sfu_server WHERE pending_call_evictions.sfu_server=''`), tenantID, userID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM call_issued_rooms WHERE tenant_id=? AND user_id=?`), tenantID, userID); err != nil {
		return nil, err
	}
	// Retained files survive the ordinary delete and have no live attachment row.
	// Keep them retryable even if an earlier discovery ran before that deletion.
	late, uploaders, err := c.retainedBlobsTx(ctx, tx, tenantID, userID, ``)
	if err != nil {
		return nil, err
	}
	if err := c.queueErasedBlobsTx(ctx, tx, ownerID, late, uploaders); err != nil {
		return nil, err
	}
	// Revoke any expiry tombstone, then drop the person's ids from the tombstones (the token
	// hash alone still answers session_revoked).
	if err := strengthenTombstonesTx(ctx, c.store, tx, userID, "", time.Now().UTC(), endRevoked); err != nil {
		return nil, err
	}
	steps := []struct {
		q    string
		args []any
	}{
		// Rooms that go whole have no member left: nobody finds or enters them until their batches end.
		{`UPDATE rooms SET name = '', topic = '', is_private = 1, dm_pair_key = NULL, closed_at = COALESCE(closed_at, ?) WHERE tenant_id = ? AND id IN (SELECT room_id FROM user_erasure_rooms WHERE actor_id = ? AND whole = 1)`, []any{time.Now().UnixMilli(), tenantID, userID}},
		{`DELETE FROM room_members WHERE tenant_id = ? AND room_id IN (SELECT room_id FROM user_erasure_rooms WHERE actor_id = ? AND whole = 1)`, []any{tenantID, userID}},
		// A meeting would open such a room again: its links end, and a later one gets a new room.
		{`DELETE FROM meetings WHERE tenant_id = ? AND room_id IN (SELECT room_id FROM user_erasure_rooms WHERE actor_id = ? AND whole = 1)`, []any{tenantID, userID}},
		{`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id IN (SELECT room_id FROM room_members WHERE tenant_id = ? AND user_id = ?)`, []any{tenantID, tenantID, userID}},
		{`DELETE FROM room_members WHERE tenant_id = ? AND user_id = ?`, []any{tenantID, userID}},
		{`DELETE FROM attachment_upload_reservations WHERE tenant_id = ? AND uploader_id = ?`, []any{tenantID, userID}},
		{`DELETE FROM device_pairings WHERE user_id = ?`, []any{userID}},
		{`UPDATE session_revocations SET user_id = '', sso_sid = '' WHERE user_id = ?`, []any{userID}},
		// Rings naming them go without ends (their grants were dropped before erasure).
		{`DELETE FROM push_wakes WHERE ring_id IN (SELECT id FROM call_rings WHERE caller_user_id = ? OR target_user_id = ?)`, []any{userID, userID}},
		{`DELETE FROM call_rings WHERE caller_user_id = ? OR target_user_id = ?`, []any{userID, userID}},
		// The account; sessions, MFA challenges, presence and push subscriptions cascade.
		{`DELETE FROM users WHERE id = ? AND (org_id = ? OR (sso_provider = 'bot' AND org_id = ''))`, []any{userID, tenantID}},
	}
	for _, s := range steps {
		if _, err := tx.ExecContext(ctx, c.store.rebind(s.q), s.args...); err != nil {
			return nil, err
		}
	}
	return late, nil
}

// listErasureRoomsTx lists the rooms with something of the actor, the ones that go whole, and one
// row for their reactions and uploads anywhere. The caller holds the locks of every room the actor
// is in (handoverErasureRooms), so no message of theirs can still arrive.
func (c *chatStore) listErasureRoomsTx(ctx context.Context, tx *sql.Tx, tenantID, actorID, ownerID string) error {
	now := time.Now().UnixMilli()
	const insert = `INSERT INTO user_erasure_rooms (actor_id, room_id, owner_user_id, tenant_id, whole, created_at) `
	for _, s := range []struct {
		q    string
		args []any
	}{
		{insert + `SELECT ?, g.id, ?, ?, 1, ? FROM (` + goneErasureRooms + `) g`, []any{actorID, ownerID, tenantID, now, actorID, tenantID, ownerID}},
		{insert + `SELECT ?, r.id, ?, ?, 0, ? FROM rooms r WHERE r.tenant_id = ? AND EXISTS (SELECT 1 FROM messages m WHERE m.room_id = r.id AND m.sender_id = ?) ON CONFLICT (actor_id, room_id) DO NOTHING`, []any{actorID, ownerID, tenantID, now, tenantID, actorID}},
		{insert + `VALUES (?, '', ?, ?, 0, ?)`, []any{actorID, ownerID, tenantID, now}},
	} {
		if _, err := tx.ExecContext(ctx, c.store.rebind(s.q), s.args...); err != nil {
			return err
		}
	}
	return nil
}

// erasureBatch is how much of a room, counted in messages of anybody, one EraseNext goes through at
// most. The store's tests set it and erasureRows lower.
var erasureBatch int64 = 1000

// erasureRows is how many messages, or reactions and uploads, one EraseNext changes at most: in a
// direct message all of a batch may be the actor's, and its row locks last as long as the batch.
var erasureRows int64 = 250

// EraseNext does the next batch of the erasure of ownerID in its own transaction and reports
// whether anything is left. A row leaves the list with the batch that finds nothing more under it,
// so a stopped erasure goes on where it was, on any replica; two at once do no harm. It returns
// the blobs it queued.
func (c *chatStore) EraseNext(ctx context.Context, ownerID string) (refs []BlobRef, open bool, err error) {
	refs, open, err = c.eraseNextTx(ctx, ownerID)
	if ErrorCode(err) == "40P01" {
		// A deadlock, for example with another person's erasure in the same room: that one goes on, and
		// the next call does this batch.
		return nil, true, nil
	}
	return refs, open, err
}

func (c *chatStore) eraseNextTx(ctx context.Context, ownerID string) (refs []BlobRef, open bool, err error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = tx.Rollback() }()
	// The state row's lock orders two workers. Reactions and uploads (room_id '') come last, so they
	// stay hidden while messages remain.
	var w struct {
		actor, room, tenant string
		whole               int
		next, since         int64
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE user_erasure_state SET user_id = user_id WHERE user_id = ?`), ownerID); err != nil {
		return nil, true, err
	}
	q := `SELECT actor_id, room_id, tenant_id, whole, next_seq, created_at FROM user_erasure_rooms WHERE owner_user_id = ? ORDER BY CASE WHEN room_id = '' THEN 1 ELSE 0 END, actor_id, room_id LIMIT 1`
	if c.store.driver == "postgres" {
		q += ` FOR UPDATE` // before the rows it names, as the org's purge locks them
	}
	err = tx.QueryRowContext(ctx, c.store.rebind(q), ownerID).
		Scan(&w.actor, &w.room, &w.tenant, &w.whole, &w.next, &w.since)
	if errors.Is(err, sql.ErrNoRows) { // nothing left, or the org was purged meanwhile
		if open, err = c.rowsErasedTx(ctx, tx, ownerID); err != nil {
			return nil, true, err
		}
		return nil, open, tx.Commit()
	}
	if err != nil {
		return nil, true, err
	}
	var uploaders map[BlobRef]string
	done := false
	if w.room == "" {
		refs, uploaders, done, err = c.eraseUploadsTx(ctx, tx, w.tenant, w.actor)
	} else {
		refs, uploaders, w.next, done, err = c.eraseRoomTx(ctx, tx, w.tenant, w.room, w.actor, w.whole != 0, w.next, w.since)
	}
	if err != nil {
		return nil, true, err
	}
	if err := c.queueErasedBlobsTx(ctx, tx, ownerID, refs, uploaders); err != nil {
		return nil, true, err
	}
	if done {
		_, err = tx.ExecContext(ctx, c.store.rebind(`DELETE FROM user_erasure_rooms WHERE actor_id = ? AND room_id = ?`), w.actor, w.room)
	} else if w.room != "" {
		_, err = tx.ExecContext(ctx, c.store.rebind(`UPDATE user_erasure_rooms SET next_seq = ? WHERE actor_id = ? AND room_id = ?`), w.next, w.actor, w.room)
	}
	if err != nil {
		return nil, true, err
	}
	// In the transaction of the last batch: nobody calls EraseNext again once the list is empty.
	if open, err = c.rowsErasedTx(ctx, tx, ownerID); err != nil {
		return nil, true, err
	}
	return refs, open, tx.Commit()
}

// rowsErasedTx reports whether rows of the erasure are left, and records when none are.
func (c *chatStore) rowsErasedTx(ctx context.Context, tx *sql.Tx, ownerID string) (open bool, err error) {
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM user_erasure_rooms WHERE owner_user_id = ?)`), ownerID).Scan(&open); err != nil || open {
		return true, err
	}
	_, err = tx.ExecContext(ctx, c.store.rebind(`UPDATE user_erasure_state SET rows_erased_at = ? WHERE user_id = ? AND rows_erased_at IS NULL`), time.Now().UnixMilli(), ownerID)
	return false, err
}

// OpenErasure is a person whose rows are not all erased yet, and since when.
type OpenErasure struct {
	OwnerID string
	Since   time.Time
}

// OpenErasures lists the erasures with rows left, the oldest first.
func (c *chatStore) OpenErasures(ctx context.Context) ([]OpenErasure, error) {
	rows, err := c.store.db.QueryContext(ctx, `SELECT owner_user_id, MIN(created_at) FROM user_erasure_rooms GROUP BY owner_user_id ORDER BY MIN(created_at), owner_user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenErasure
	for rows.Next() {
		var o OpenErasure
		var since int64
		if err := rows.Scan(&o.OwnerID, &since); err != nil {
			return nil, err
		}
		o.Since = time.UnixMilli(since)
		out = append(out, o)
	}
	return out, rows.Err()
}

// eraseRoomTx goes through the next erasureBatch messages of a room (counted, as their numbers jump
// after a restore), or fewer once erasureRows of them change: the actor's become tombstones, or, in
// a room that goes whole, everybody's go, and at the end the room itself. end is where the next
// batch begins.
func (c *chatStore) eraseRoomTx(ctx context.Context, tx *sql.Tx, tenantID, roomID, actorID string, whole bool, next, since int64) (refs []BlobRef, uploaders map[BlobRef]string, end int64, done bool, err error) {
	var last int64
	err = tx.QueryRowContext(ctx, c.store.rebind(`SELECT last_seq FROM rooms WHERE tenant_id = ? AND id = ?`), tenantID, roomID).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, next, true, nil // deleted meanwhile, with everything in it
	}
	if err != nil {
		return nil, nil, next, false, err
	}
	err = tx.QueryRowContext(ctx, c.store.rebind(`SELECT seq FROM messages WHERE room_id = ? AND seq >= ? ORDER BY seq LIMIT 1 OFFSET ?`), roomID, next, erasureBatch).Scan(&end)
	if errors.Is(err, sql.ErrNoRows) {
		end = last + 1
	} else if err != nil {
		return nil, nil, next, false, err
	}
	window, args := `room_id = ? AND seq >= ? AND seq < ?`, []any{roomID, next, end}
	if !whole {
		window, args = window+` AND sender_id = ?`, append(args, actorID)
	}
	var full int64
	err = tx.QueryRowContext(ctx, c.store.rebind(`SELECT seq FROM messages WHERE `+window+` ORDER BY seq LIMIT 1 OFFSET ?`), append(slices.Clone(args), erasureRows-1)...).Scan(&full)
	if err == nil {
		end = full + 1
		args[2] = end
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, next, false, err
	}
	refs, uploaders, err = blobRefs(tx.QueryContext(ctx, c.store.rebind(`DELETE FROM attachments WHERE message_id IN (SELECT id FROM messages WHERE `+window+`) RETURNING id, tenant_id, blob_key, uploader_id`), args...))
	if err != nil {
		return nil, nil, next, false, err
	}
	done = end > last
	if !whole {
		_, err = tx.ExecContext(ctx, c.store.rebind(`UPDATE messages SET body = '', original_body = '', sender_name = '', deleted_at = COALESCE(deleted_at, ?) WHERE `+window), append([]any{since}, args...)...)
		return refs, uploaders, end, done, err
	}
	for _, q := range []string{c.deleteReactions(`message_id IN (SELECT id FROM messages WHERE ` + window + `)`), `DELETE FROM messages WHERE ` + window} {
		if _, err := tx.ExecContext(ctx, c.store.rebind(q), args...); err != nil {
			return nil, nil, next, false, err
		}
	}
	if !done {
		return refs, uploaders, end, false, nil
	}
	staged, by, err := blobRefs(tx.QueryContext(ctx, c.store.rebind(c.deleteUploads(`room_id = ?`)), roomID))
	if err != nil {
		return nil, nil, next, false, err
	}
	maps.Copy(uploaders, by)
	_, err = tx.ExecContext(ctx, c.store.rebind(`DELETE FROM rooms WHERE tenant_id = ? AND id = ?`), tenantID, roomID)
	return append(refs, staged...), uploaders, end, true, err
}

// eraseUploadsTx deletes the next erasureRows reactions of the actor and as many of their uploads
// that no message of theirs led to. It is done once none is left, and then also queues their files
// that somebody else's delete retained since the first step.
func (c *chatStore) eraseUploadsTx(ctx context.Context, tx *sql.Tx, tenantID, actorID string) (refs []BlobRef, uploaders map[BlobRef]string, done bool, err error) {
	refs, uploaders, err = blobRefs(tx.QueryContext(ctx, c.store.rebind(c.deleteUploads(`tenant_id = ? AND uploader_id = ?`, erasureRows)), tenantID, actorID))
	if err != nil {
		return nil, nil, false, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(c.deleteReactions(`user_id = ?`, erasureRows)), actorID); err != nil {
		return nil, nil, false, err
	}
	// Not counted from the deletes: they skip what another transaction deleted meanwhile.
	var left bool
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM attachments WHERE tenant_id = ? AND uploader_id = ?) OR EXISTS (SELECT 1 FROM message_reactions WHERE user_id = ?)`), tenantID, actorID, actorID).Scan(&left); err != nil || left {
		return refs, uploaders, false, err
	}
	retained, by, err := c.retainedBlobsTx(ctx, tx, tenantID, actorID, ` AND NOT EXISTS (SELECT 1 FROM pending_blob_deletes p WHERE p.tenant_id = v.tenant_id AND p.blob_key = v.blob_key AND p.uploader_id <> '')`)
	maps.Copy(uploaders, by)
	return append(refs, retained...), uploaders, true, err
}

// retainedBlobsTx lists the files of an uploader whose rows an ordinary delete removed.
func (c *chatStore) retainedBlobsTx(ctx context.Context, tx *sql.Tx, tenantID, uploaderID, and string) ([]BlobRef, map[BlobRef]string, error) {
	return blobRefs(tx.QueryContext(ctx, c.store.rebind(`SELECT '', tenant_id, blob_key, uploader_id FROM retained_attachment_versions v WHERE tenant_id=? AND uploader_id=?`+and), tenantID, uploaderID))
}

// deleteUploads deletes the attachments under where, at most limit, and locks them in the order of
// PurgeOrphanAttachments. deleteReactions does the same in the order of the primary key.
func (c *chatStore) deleteUploads(where string, limit ...int64) string {
	return c.deleteInOrder("attachments", "id", where, "created_at, id", limit) + ` RETURNING id, tenant_id, blob_key, uploader_id`
}

func (c *chatStore) deleteReactions(where string, limit ...int64) string {
	const key = "message_id, user_id, emoji"
	return c.deleteInOrder("message_reactions", key, where, key, limit)
}

func (c *chatStore) deleteInOrder(table, key, where, order string, limit []int64) string {
	q := `WITH chosen AS (SELECT ` + key + ` FROM ` + table + ` WHERE ` + where + ` ORDER BY ` + order
	if len(limit) > 0 {
		q += ` LIMIT ` + strconv.FormatInt(limit[0], 10)
	}
	if c.store.driver == "postgres" {
		q += ` FOR UPDATE`
	}
	return q + `) DELETE FROM ` + table + ` WHERE (` + key + `) IN (SELECT ` + key + ` FROM chosen)`
}

// blobRefs reads (id, tenant_id, blob_key, uploader_id) rows, the uploaders by blob.
func blobRefs(rows *sql.Rows, err error) ([]BlobRef, map[BlobRef]string, error) {
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var refs []BlobRef
	uploaders := map[BlobRef]string{}
	for rows.Next() {
		var r BlobRef
		var uploader string
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Key, &uploader); err != nil {
			return nil, nil, err
		}
		refs = append(refs, r)
		uploaders[BlobRef{TenantID: r.TenantID, Key: r.Key}] = uploader
	}
	return refs, uploaders, rows.Err()
}

// queueErasedBlobsTx queues the blobs of rows deleted in tx, so a failed delete after the commit is
// retried (PendingBlobDeletes) instead of lost with its row. Each keeps its uploader (another
// person's file in a room this erasure removes included), so that person's erasure waits for it too.
func (c *chatStore) queueErasedBlobsTx(ctx context.Context, tx *sql.Tx, ownerID string, refs []BlobRef, uploaders map[BlobRef]string) error {
	for _, r := range refs {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_blob_deletes (tenant_id, blob_key, user_id, uploader_id) VALUES (?, ?, ?, ?) ON CONFLICT (tenant_id, blob_key) DO UPDATE SET uploader_id = excluded.uploader_id WHERE pending_blob_deletes.uploader_id = ''`), r.TenantID, r.Key, ownerID, uploaders[BlobRef{TenantID: r.TenantID, Key: r.Key}]); err != nil {
			return err
		}
	}
	return nil
}
