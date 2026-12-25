package store

import (
	"context"
	"slices"

	"github.com/Busnes-app/ky_server_base/internal/blobs"
)

// AttachmentFile is a stored file and what its attachment row says about the content.
type AttachmentFile struct {
	BlobKey, SHA256Hex string
	SizeBytes          int64
}

// AdoptedFiles is how the stored files of one org compare with its rows.
type AdoptedFiles struct {
	Found      []AttachmentFile // live attachments whose file is there, with the recorded size
	Renumbered int              // rows, live or deleted, that recorded another version of their file
	Missing    int              // live attachments without a file
	Hidden     int              // live attachments whose file is there, but only behind a delete marker
	WrongSize  int              // live attachments whose file has another size; left as they are
	// Deleted are visible files of attachments deleted before, and every visible file of a deleted
	// org, purged or not: they have to be hidden.
	Deleted []string
	// WithoutRow are visible files no row knows, live, deleted or queued for deletion.
	WithoutRow []string
}

// FileOrgs lists the orgs that have attachment rows, live or deleted.
func (c *chatStore) FileOrgs(ctx context.Context) ([]string, error) {
	return c.fileColumn(ctx, `SELECT tenant_id FROM attachments UNION SELECT tenant_id FROM retained_attachment_versions ORDER BY tenant_id`)
}

func (c *chatStore) fileColumn(ctx context.Context, q string, args ...any) (out []string, err error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AdoptFiles is the offline step after an org's files were copied into another bucket, which gives
// every object a new version: it compares the org's rows with files (by blob key, all the org has in
// the store) and, with apply, records the versions that are there now. Without apply it only
// compares. It changes no file, and is safe to repeat.
func (c *chatStore) AdoptFiles(ctx context.Context, tenantID string, files map[string]blobs.FileVersion, apply bool) (AdoptedFiles, error) {
	var out AdoptedFiles
	known := map[string]bool{}
	type change struct{ row, from, to string } // row: the attachment ID or the retained blob key
	var live, retained []change

	// A deleted org keeps nothing visible. Its purge may be over, and would not come back for a file.
	var gone bool
	if err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM tenants WHERE id = ? AND status = 'deleted')`), tenantID).Scan(&gone); err != nil {
		return out, err
	}
	if gone {
		protected, err := c.isProtectedTenant(ctx, c.store.db, tenantID)
		if err != nil {
			return out, err
		}
		gone = !protected
	}

	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`SELECT id, blob_key, version_id, size_bytes, sha256_hex FROM attachments WHERE tenant_id = ? ORDER BY id`), tenantID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var f AttachmentFile
		var id, version string
		if err := rows.Scan(&id, &f.BlobKey, &version, &f.SizeBytes, &f.SHA256Hex); err != nil {
			return out, err
		}
		known[f.BlobKey] = true
		file, there := files[f.BlobKey]
		switch {
		case gone:
			if file.VersionID != "" && file.VersionID != version {
				live = append(live, change{id, version, file.VersionID})
			}
		case !there:
			out.Missing++
		case file.VersionID == "":
			out.Hidden++
		case file.SizeBytes != f.SizeBytes:
			out.WrongSize++
		default:
			out.Found = append(out.Found, f)
			if file.VersionID != version {
				live = append(live, change{id, version, file.VersionID})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// The newest row of a key first: it is the one that takes the new number. An older one's version
	// is gone, and the expiry sweep releases it.
	rows, err = c.store.db.QueryContext(ctx, c.store.rebind(`SELECT blob_key, version_id FROM retained_attachment_versions WHERE tenant_id = ? ORDER BY blob_key, retained_at DESC, version_id`), tenantID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	recorded := map[string][]string{}
	for rows.Next() {
		var key, version string
		if err := rows.Scan(&key, &version); err != nil {
			return out, err
		}
		recorded[key] = append(recorded[key], version)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	for key, versions := range recorded {
		file := files[key]
		if known[key] || file.VersionID == "" { // a live row owns the file, or there is nothing to hide
			known[key] = true
			continue
		}
		known[key] = true
		if !gone {
			out.Deleted = append(out.Deleted, key)
		}
		if !slices.Contains(versions, file.VersionID) {
			retained = append(retained, change{key, versions[0], file.VersionID})
		}
	}

	queued, err := c.fileColumn(ctx, `SELECT blob_key FROM pending_blob_deletes WHERE tenant_id = ?`, tenantID)
	if err != nil {
		return out, err
	}
	for _, key := range queued {
		known[key] = true
	}
	for key, file := range files {
		switch {
		case file.VersionID == "":
		case gone:
			out.Deleted = append(out.Deleted, key)
		case !known[key]:
			out.WithoutRow = append(out.WithoutRow, key)
		}
	}
	slices.Sort(out.Deleted)
	slices.Sort(out.WithoutRow)
	out.Renumbered = len(live) + len(retained)
	if !apply || out.Renumbered == 0 {
		return out, nil
	}

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range []struct {
		update  string
		changes []change
	}{
		{`UPDATE attachments SET version_id = ? WHERE tenant_id = ? AND id = ? AND version_id = ?`, live},
		{`UPDATE retained_attachment_versions SET version_id = ? WHERE tenant_id = ? AND blob_key = ? AND version_id = ?`, retained},
	} {
		stmt, err := tx.PrepareContext(ctx, c.store.rebind(t.update))
		if err != nil {
			return out, err
		}
		defer stmt.Close()
		for _, ch := range t.changes {
			if _, err := stmt.ExecContext(ctx, ch.to, tenantID, ch.row, ch.from); err != nil {
				return out, err
			}
		}
	}
	return out, tx.Commit()
}
