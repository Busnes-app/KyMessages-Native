package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

const (
	maxAttachmentsPerMessage = 10
	// A message may also carry each file's encrypted thumbnail, itself an attachment.
	maxAttachmentIDsPerMessage = 2 * maxAttachmentsPerMessage
	// encryptedFilename is the only name an end-to-end encrypted upload has on the server.
	encryptedFilename = "encrypted.bin"
	// multipartEnvelopeOverhead leaves headroom for multipart boundaries and headers
	// without allowing arbitrary request inflation beyond MaxUploadBytes.
	multipartEnvelopeOverhead = 64 << 10
	// The object store can spend two minutes publishing the blob after the body is read.
	attachmentCommitGrace = 3 * time.Minute
)

// attachmentUploadDeadline is a minute plus the upload limit at 128 KiB/s (about 1 Mbit/s),
// so a slow uplink can finish the largest allowed file: 25 MiB gets about 4 minutes.
func attachmentUploadDeadline(maxBytes int64) time.Duration {
	return time.Minute + time.Duration(maxBytes/(128<<10))*time.Second
}

// A file and its thumbnail are two uploads, so ten photos are twenty.
var chatLimitUploads = chatLimit{scope: "chat-uploads:", perMinute: 60}

func (s *Server) maxUploadBytes() int64 {
	if s.config != nil && s.config.Attachments.MaxUploadBytes > 0 {
		return s.config.Attachments.MaxUploadBytes
	}
	return config.DefaultMaxUploadBytes
}

func (s *Server) maxTotalAttachmentBytes() int64 {
	if s.config != nil && s.config.Attachments.MaxTotalBytes > 0 {
		return s.config.Attachments.MaxTotalBytes
	}
	return config.DefaultMaxTotalAttachmentBytes
}

func (s *Server) maxPendingUserBytes() int64 {
	if s.config != nil && s.config.Attachments.MaxPendingUserBytes > 0 {
		return s.config.Attachments.MaxPendingUserBytes
	}
	return config.DefaultMaxPendingUserBytes
}

func (s *Server) pendingAttachmentTTL() time.Duration {
	if s.config != nil && s.config.Attachments.PendingTTL > 0 {
		return s.config.Attachments.PendingTTL
	}
	return config.DefaultPendingAttachmentTTL
}

// isAttachmentUploadPath reports whether path is POST /api/v1/rooms/{id}/attachments.
// ServeHTTP skips the generic 1 MiB JSON cap for this route so handleChatUploadAttachment
// can apply its own MaxUploadBytes + multipart headroom limit immediately.
func isAttachmentUploadPath(path string) bool {
	const prefix = "/api/v1/rooms/"
	const suffix = "/attachments"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return false
	}
	roomID := path[len(prefix) : len(path)-len(suffix)]
	return roomID != "" && !strings.Contains(roomID, "/")
}

// POST /api/v1/rooms/{id}/attachments[?encrypted=1]
// Accepts multipart/form-data with a single "file" part, validates size and storage quotas,
// writes the blob under a server-generated flat key, and creates an unattached attachment record
// owned by the uploader that can then be linked via POST /api/v1/rooms/{id}/messages.
// With encrypted=1 the file is client ciphertext (E5): it must be the only part, and it is stored
// as application/octet-stream named encrypted.bin, never sniffed, whatever name the client sent.
// Without it the upload is refused (e2ee_required): since E4 bots encrypt their files too.
func (s *Server) handleChatUploadAttachment(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		s.writeError(w, http.StatusServiceUnavailable, "Attachment storage unavailable")
		return
	}
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitUploads) {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	vals, flagged := query["encrypted"]
	if err != nil || len(query) > 1 || (flagged && (len(vals) != 1 || vals[0] != "1")) || (len(query) == 1 && !flagged) {
		s.writeError(w, http.StatusBadRequest, "The only upload parameter is encrypted=1")
		return
	}
	if !flagged {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "Files are end-to-end encrypted: upload ciphertext with encrypted=1",
			"code":  CodeE2EERequired,
		})
		return
	}

	roomID := r.PathValue("id")
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Room not found")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to verify room")
		return
	}
	if room.ClosedAt != nil {
		s.writeError(w, http.StatusConflict, "Room is closed")
		return
	}

	maxBytes := s.maxUploadBytes()
	limits := store.AttachmentQuotaLimits{
		MaxUploadBytes:      maxBytes,
		MaxTotalBytes:       s.maxTotalAttachmentBytes(),
		MaxPendingUserBytes: s.maxPendingUserBytes(),
		Pool:                s.poolActive(tenantID),
		ActiveUploader:      s.config.Tenancy.IsMultiTenant(),
	}
	if s.config.Tenancy.IsMultiTenant() {
		limits.MaxTotalBytes = 0 // the org pool replaces the install-wide per-tenant cap
	}

	// Extend read deadline for larger uploads on real connections; ignored on httptest recorders.
	uploadBudget := attachmentUploadDeadline(maxBytes)
	responseBudget := uploadBudget + attachmentCommitGrace
	now := time.Now()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(now.Add(uploadBudget))
	_ = controller.SetWriteDeadline(now.Add(responseBudget))
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+multipartEnvelopeOverhead)

	mr, err := r.MultipartReader()
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "Request must be multipart/form-data with a file field")
		return
	}

	var filePart io.ReadCloser
	var rawFilename string
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("File exceeds maximum size of %d bytes", maxBytes))
				return
			}
			s.writeError(w, http.StatusBadRequest, "Malformed multipart upload")
			return
		}
		if part.FormName() == "file" {
			filePart = part
			rawFilename = part.FileName()
			break
		}
		_ = part.Close()
		s.writeError(w, http.StatusBadRequest, "An encrypted upload carries only its file")
		return
	}
	if filePart == nil {
		s.writeError(w, http.StatusBadRequest, "Missing file field in multipart upload")
		return
	}
	defer filePart.Close()

	requestedBytes := maxBytes
	if r.ContentLength > 0 && r.ContentLength < requestedBytes {
		requestedBytes = r.ContentLength
	}
	reserve := func() (*store.AttachmentQuotaReservation, error) {
		return s.store.Chat().ReserveAttachmentQuota(r.Context(), tenantID, user.ID, requestedBytes, limits, responseBudget)
	}
	res, err := reserve()
	// No usable grant, or less of it than this upload may need: report the org once and look
	// again (a short reservation is released first, so the report does not count it). The
	// attempt limit keeps a full org from turning every upload into a KyIdentity call.
	short := err == nil && res.LimitingKind == store.AttachmentQuotaLimitPool
	if (short || errors.Is(err, store.ErrPoolUnavailable) || errors.Is(err, store.ErrPoolFull)) &&
		s.allowAccountAttempt("pool-sync:"+tenantID, 6, time.Minute) {
		if short {
			_ = s.store.Chat().ReleaseAttachmentQuota(r.Context(), tenantID, res.ID)
		}
		if rerr := s.refreshOrgPool(r.Context(), tenantID); rerr == nil || short {
			res, err = reserve()
		}
	}
	if err != nil {
		if s.writePoolError(w, err) {
			return
		}
		switch {
		case errors.Is(err, store.ErrAttachmentUploadQuotaExceeded):
			s.writeError(w, http.StatusRequestEntityTooLarge, "File exceeds organization upload limit")
		case errors.Is(err, store.ErrAttachmentTenantQuotaExceeded):
			s.writeError(w, http.StatusRequestEntityTooLarge, "Workspace attachment storage quota exceeded")
		case errors.Is(err, store.ErrAttachmentPendingQuotaExceeded):
			s.writeError(w, http.StatusRequestEntityTooLarge, "Pending attachment quota exceeded; send or remove staged uploads first")
		default:
			s.writeError(w, http.StatusInternalServerError, "Failed to reserve attachment storage quota")
		}
		return
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		_ = s.store.Chat().ReleaseAttachmentQuota(relCtx, tenantID, res.ID)
	}()

	quotaErrMsg := fmt.Sprintf("File exceeds maximum size of %d bytes", maxBytes)
	if s.config.Tenancy.IsMultiTenant() && res.LimitingKind == store.AttachmentQuotaLimitUpload {
		quotaErrMsg = fmt.Sprintf("File exceeds maximum size of %d bytes", res.ReservedBytes)
	}
	switch res.LimitingKind {
	case store.AttachmentQuotaLimitPending:
		quotaErrMsg = "Pending attachment quota exceeded; send or remove staged uploads first"
	case store.AttachmentQuotaLimitTenant:
		quotaErrMsg = "Workspace attachment storage quota exceeded"
	}

	attID := "att_" + uuid.Must(uuid.NewV7()).String()
	rawFilename = encryptedFilename
	// Nothing may follow the ciphertext either: the whole body is checked before the blob is
	// put in place, so a refused upload never leaves one behind.
	var body io.Reader = &soleFile{part: filePart, rest: mr}
	// Durable before any byte is written: if this request dies between the blob and its row, the
	// sweep erases the blob once the upload's deadline has passed (its commit removes the intent).
	intentDue := time.Now().Add(responseBudget).UnixMilli()
	// The last check before any byte is written (store.AdmitUpload): the reservation must survive
	// (an erasure removes it), the uploader still serve and the org not be deleted; the intent is
	// recorded in that same transaction, so an erasure always sees an upload that may publish.
	if err := s.store.Chat().AdmitUpload(r.Context(), tenantID, res.ID, attID, user.ID, s.config.Tenancy.IsMultiTenant(), intentDue); err != nil {
		if errors.Is(err, store.ErrForbidden) {
			s.writeError(w, http.StatusForbidden, "Uploads are not accepted for this account")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to store uploaded file")
		return
	}
	putRes, err := s.blobs.Put(r.Context(), tenantID, attID, body, res.ReservedBytes, blobs.PutOptions{Opaque: true, Person: user.ID})
	if err != nil {
		s.holdFailedUpload(r.Context(), tenantID, attID)
		var maxErr *http.MaxBytesError
		switch {
		case errors.Is(err, errTrailingPart):
			s.writeError(w, http.StatusBadRequest, "An encrypted upload carries only its file")
		case (errors.Is(err, blobs.ErrTooLarge) || errors.As(err, &maxErr)) && res.LimitingKind == store.AttachmentQuotaLimitPool:
			s.writePoolError(w, store.ErrPoolFull)
		case errors.Is(err, blobs.ErrTooLarge) || errors.As(err, &maxErr):
			s.writeError(w, http.StatusRequestEntityTooLarge, quotaErrMsg)
		case errors.Is(err, blobs.ErrEmpty):
			s.writeError(w, http.StatusBadRequest, "File cannot be empty")
		case errors.Is(err, blobs.ErrBusy):
			s.writeAttachmentsBusy(w)
		default:
			s.writeError(w, http.StatusInternalServerError, "Failed to store uploaded file")
		}
		return
	}

	att := &store.Attachment{
		ID:         attID,
		TenantID:   tenantID,
		RoomID:     roomID,
		UploaderID: user.ID,
		BlobKey:    putRes.Key,
		Filename:   blobs.SanitizeFilename(rawFilename),
		MimeType:   putRes.MimeType,
		SizeBytes:  putRes.SizeBytes,
		SHA256Hex:  putRes.SHA256Hex,
		VersionID:  putRes.VersionID,
	}
	if err := s.store.Chat().CommitAttachmentWithQuota(r.Context(), res.ID, att, limits); err != nil {
		if errors.Is(err, store.ErrAttachmentNotCommitted) {
			// This refusal happened before the insert. Publication may have finished
			// after an earlier sweep erased the key or found it absent.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			if err := s.store.Chat().QueueLateUploadCleanup(ctx, tenantID, putRes.Key, user.ID); err != nil {
				log.Printf("[ATTACHMENTS] could not queue late upload %s: %v", putRes.Key, err)
				if eraseErr := s.blobs.Erase(tenantID, putRes.Key); eraseErr != nil {
					log.Printf("[ATTACHMENTS] late upload %s remains: %v", putRes.Key, eraseErr)
				}
			}
		}
		// Once Commit is attempted, the persisted intent decides cleanup.
		if s.writePoolError(w, err) {
			return
		}
		switch {
		case errors.Is(err, store.ErrAttachmentInvalid):
			s.writeError(w, http.StatusRequestTimeout, "The upload took too long; send the file again")
		case errors.Is(err, store.ErrAttachmentUploadQuotaExceeded):
			s.writeError(w, http.StatusRequestEntityTooLarge, "File exceeds organization upload limit")
		case errors.Is(err, store.ErrAttachmentTenantQuotaExceeded):
			s.writeError(w, http.StatusRequestEntityTooLarge, "Workspace attachment storage quota exceeded")
		case errors.Is(err, store.ErrAttachmentPendingQuotaExceeded):
			s.writeError(w, http.StatusRequestEntityTooLarge, "Pending attachment quota exceeded; send or remove staged uploads first")
		case errors.Is(err, store.ErrForbidden):
			s.writeError(w, http.StatusForbidden, "Account is disabled or inactive")
		default:
			s.writeError(w, http.StatusInternalServerError, "Failed to save attachment metadata")
		}
		return
	}
	committed = true

	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusCreated, map[string]any{"attachment": att})
}

var errTrailingPart = errors.New("encrypted upload has more than its file")

// soleFile reads an encrypted upload's file part and, where that part ends, fails unless the
// multipart body ends there too, so Put refuses the blob before committing it.
type soleFile struct {
	part io.Reader
	rest *multipart.Reader
}

func (f *soleFile) Read(p []byte) (int, error) {
	n, err := f.part.Read(p)
	if errors.Is(err, io.EOF) {
		// Another part is a refusal of its own; a failed read (the body over its size) stays that error.
		switch _, next := f.rest.NextPart(); {
		case next == nil:
			return n, errTrailingPart
		case !errors.Is(next, io.EOF):
			return n, next
		}
	}
	return n, err
}

// uploadWriteSettle is how long after a failed object write the write may still land: an error
// seen by the client does not prove the store dropped it. Twice the object-operation bound.
const uploadWriteSettle = 2 * blobs.ObjectOpTimeout

// holdFailedUpload keeps the intent of an upload whose object write failed, due only after
// uploadWriteSettle. It never erases or clears on the failure: only the sweep's later exact-key
// listing, which then finds the object or nothing for good, may clear it. Until then the
// uploader's erasure and the org's purge wait for it.
func (s *Server) holdFailedUpload(ctx context.Context, tenantID, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.Chat().HoldUploadIntent(ctx, tenantID, key, time.Now().Add(uploadWriteSettle)); err != nil {
		log.Printf("[ATTACHMENTS] failed upload's intent kept at its own deadline: %v", err)
	}
}

// eraseQueued erases blobs whose deletes are queued and clears the ones that went; a failure stays
// queued for the next sweep.
func (s *Server) eraseQueued(ctx context.Context, refs []store.BlobRef) {
	var done []store.BlobRef
	for _, ref := range refs {
		if err := s.blobs.Erase(ref.TenantID, ref.Key); err != nil {
			// Hidden and awaiting the bucket's lifecycle, an invalid address, or a failure: it
			// stays queued for the sweep, which confirms the removal.
			if errors.Is(err, blobs.ErrErasurePending) {
				continue
			}
			log.Printf("[ATTACHMENTS] blob %s not erased yet (queued for the sweep): %v", ref.Key, err)
			continue
		}
		done = append(done, ref)
	}
	if len(done) > 0 {
		if err := s.store.Chat().ClearPendingBlobDeletes(ctx, done); err != nil {
			log.Printf("[ATTACHMENTS] erased blobs stay queued (the sweep clears them): %v", err)
		}
	}
}

// writeAttachmentsBusy answers blobs.ErrBusy: the file waited for its room in memory and got none.
func (s *Server) writeAttachmentsBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The server is handling many files right now; try again", "code": "busy"})
}

// GET /api/v1/attachments/{id}
// Verifies room membership (returning 404 on missing/unauthorized to prevent enumeration),
// restricts unattached staged blobs to their uploader, rejects blobs belonging to deleted
// messages, and serves bytes with strict anti-XSS headers. Inline disposition is granted
// only when ?inline=1 is requested AND the stored MIME type is a verified safe raster image.
func (s *Server) handleChatDownloadAttachment(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		s.writeError(w, http.StatusServiceUnavailable, "Attachment storage unavailable")
		return
	}
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}

	attID := strings.TrimSpace(r.PathValue("id"))
	if !blobs.ValidKey(attID) {
		s.writeError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}

	att, err := s.store.Chat().GetAttachment(r.Context(), tenantID, attID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Attachment not found")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to load attachment")
		return
	}

	if _, err := s.store.Chat().GetRoomMember(r.Context(), tenantID, att.RoomID, user.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Attachment not found")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to verify room membership")
		return
	}

	// Unattached (staged) uploads are private to the uploader until posted in a message.
	if att.MessageID == "" {
		if att.UploaderID != user.ID {
			s.writeError(w, http.StatusNotFound, "Attachment not found")
			return
		}
	} else {
		msg, err := s.store.Chat().GetMessage(r.Context(), tenantID, att.RoomID, att.MessageID)
		if err != nil || msg.DeletedAt != nil {
			s.writeError(w, http.StatusNotFound, "Attachment not found")
			return
		}
	}

	// Give an authorized transfer a bounded budget for opening and streaming the file.
	streamBudget := 30*time.Second + time.Duration(att.SizeBytes/(64<<10))*time.Second
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(streamBudget))
	f, _, err := s.blobs.Open(r.Context(), att.TenantID, att.BlobKey, att.SizeBytes, user.ID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, blobs.ErrInvalidKey) {
			s.writeError(w, http.StatusNotFound, "Attachment not found")
			return
		}
		if errors.Is(err, blobs.ErrBusy) {
			s.writeAttachmentsBusy(w)
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to open attachment")
		return
	}
	defer f.Close()

	safeMIME := blobs.SafeServeMIME(att.MimeType)
	dispositionType := "attachment"
	if r.URL.Query().Get("inline") == "1" && blobs.IsInlineSafeImage(safeMIME) {
		dispositionType = "inline"
	}
	disposition := mime.FormatMediaType(dispositionType, map[string]string{
		"filename": blobs.SanitizeFilename(att.Filename),
	})
	if disposition == "" {
		disposition = dispositionType
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", safeMIME)
	w.Header().Set("Content-Disposition", disposition)

	modTime := time.UnixMilli(att.CreatedAt).UTC()
	http.ServeContent(w, r, blobs.SanitizeFilename(att.Filename), modTime, f)
}

// GET /api/v1/rooms/{id}/attachments
// Lists the caller's own staged uploads in a room they belong to, so a reloaded composer can
// show, send or remove what still counts against their pending quota.
func (s *Server) handleChatListStagedAttachments(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.store.Chat().GetRoomMember(r.Context(), tenantID, roomID, user.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Room not found")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to verify room membership")
		return
	}
	list, err := s.store.Chat().ListStagedAttachments(r.Context(), tenantID, roomID, user.ID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to list attachments")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, map[string]any{"attachments": list})
}

// DELETE /api/v1/attachments/{id}
// Allows an uploader to discard an unposted (staged) attachment before sending a message,
// freeing both the database row and disk blob immediately.
func (s *Server) handleChatDeleteAttachment(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		s.writeError(w, http.StatusServiceUnavailable, "Attachment storage unavailable")
		return
	}
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}

	attID := strings.TrimSpace(r.PathValue("id"))
	if !blobs.ValidKey(attID) {
		s.writeError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	blobKey, err := s.store.Chat().DeleteStagedAttachment(r.Context(), tenantID, attID, user.ID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			s.writeError(w, http.StatusNotFound, "Attachment not found")
		case errors.Is(err, store.ErrAttachmentInvalid):
			s.writeError(w, http.StatusConflict, "Attachment is already attached to a message")
		default:
			s.writeError(w, http.StatusInternalServerError, "Failed to delete attachment")
		}
		return
	}
	// Never sent: no retained copy is kept (§9.4 retains posted files). Queued with the row's
	// removal, so a failed erase is retried by the sweep.
	s.eraseQueued(r.Context(), []store.BlobRef{{TenantID: tenantID, Key: blobKey}})
	w.WriteHeader(http.StatusNoContent)
}

// SweepOrphanAttachments removes expired unposted (staged) attachments from the database
// and local blob store, along with stale crashed .upload-* temp files.
func (s *Server) SweepOrphanAttachments(ctx context.Context, now time.Time) (int, error) {
	if s.blobs == nil {
		return 0, nil
	}
	if err := s.relocateFlatBlobs(ctx); err != nil && ctx.Err() == nil {
		log.Printf("[ATTACHMENTS] flat blob relocation incomplete (retrying next sweep): %v", err)
	}
	cutoff := now.Add(-s.pendingAttachmentTTL()).UnixMilli()
	deleted := 0
	// Each batch removes expired staged rows and queues their blobs in the same transaction; the
	// bounded drain below erases them, so this loop issues no storage request of its own.
	for ctx.Err() == nil {
		keys, err := s.store.Chat().PurgeOrphanAttachments(ctx, cutoff, 200)
		if err != nil {
			return deleted, err
		}
		deleted += len(keys)
		if len(keys) < 200 {
			break
		}
	}
	// Hosted: retained versions past the bucket's noncurrent expiry stop counting once the bucket
	// confirms them gone. Its own budget leaves the drain below time to run.
	if s.config != nil && s.config.Attachments.RetainedVersionTTL > 0 {
		rctx, cancel := context.WithTimeout(ctx, s.retainedExpiryBudget())
		run, err := s.reconcileRetainedVersions(rctx, now)
		cancel()
		logRetainedExpiry(run, err)
	}
	// Every mode: staged removals and abandoned uploads that failed to erase, and (multi) erasures.
	drained, err := s.drainPendingBlobDeletes(ctx, now)
	if err != nil || drained.incomplete() > 0 || drained.Pending > 0 {
		log.Printf("[ATTACHMENTS] queued blob deletes: erased=%d pending_lifecycle=%d; incomplete invalid=%d failed=%d unstarted=%d unrecorded=%d (retried next sweep) %v",
			drained.Erased, drained.Pending, drained.Invalid, drained.Failed, drained.Unstarted, drained.Unrecorded, errOrEmpty(err))
	}
	s.blobs.SweepStaleTemps(time.Hour)
	return deleted, nil
}

// sharedBlobVolume makes a multi-mode store prove it is the volume every replica shares.
func sharedBlobVolume(st store.Store, bs *blobs.Store) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return bs.EnsureStoreID(func(id string) (string, error) {
		return st.Settings().SetSettingOnce(ctx, "blobs.store_id", id)
	})
}

// relocateFlatBlobs moves blobs stored flat (written before the org layout, or by a replica of
// an older build during a rolling upgrade) to their org paths. It runs on every attachment
// sweep, under that job's lease; a flat file is cheap to find (the directory's top level), and
// reads find it meanwhile through the flat fallback. A file with no attachment row (an upload
// still committing, or an orphan) is left alone.
func (s *Server) relocateFlatBlobs(ctx context.Context) error {
	disk, ok := s.blobs.(*blobs.Store)
	if !ok || !disk.OrgLayout() {
		return nil
	}
	keys, err := disk.FlatKeys()
	if err != nil {
		return err
	}
	for _, key := range keys {
		tenantID, err := s.store.Chat().AttachmentTenant(ctx, key)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		// A row whose org is not a valid name was never servable; skip it.
		if err := disk.Relocate(tenantID, key); err != nil && !errors.Is(err, blobs.ErrInvalidKey) {
			return err
		}
	}
	return nil
}

// eraseUser deletes one person's data for user.erased. First the account stops serving and
// loses every grant, and its sockets, calls and bots are disconnected, so nothing admitted later
// can recreate access. Then store.BeginErasure deletes the person's few rows and hides the many
// (messages, reactions, files) that finishErasure and ContinueErasures delete in batches, each
// queueing the blobs it named in its transaction. It does no storage work: the
// attachment sweep erases the queued blobs, each within its own deadline, so a slow object never
// holds up the erased-subject feed or the org refresh that follow. The erasure is recorded complete (`sso.user_erased`) only when every object it waits for is
// confirmed absent and no row is left: its own queued deletes, every queued, staged or still-uploading blob of the
// person or their bots (another person's erasure included), no queued delete of unknown uploader
// in the org, and, in a deleted org, the org's whole prefix (MarkTenantPurged).
func (s *Server) eraseUser(ctx context.Context, user *store.User, revoke func(context.Context, string) error) error {
	if err := s.store.Chat().DeactivateForErasure(ctx, user.OrgID, user.ID); err != nil {
		return err
	}
	if err := s.store.Sessions().DeleteUserSessions(ctx, user.ID); err != nil {
		return err
	}
	if err := revoke(ctx, user.ID); err != nil {
		return err
	}
	if _, err := s.store.Chat().BeginErasure(ctx, user.OrgID, user); err != nil {
		return err
	}
	if err := revoke(ctx, user.ID); err != nil {
		return err
	}
	if s.calls != nil {
		return s.calls.DrainCleanup(ctx, user.OrgID, user.ID)
	}
	return nil
}

// blobEraseTimeout bounds one queued blob's erase (or, under lifecycle erasure, its listing and
// hide), so a slow object costs at most this much of a sweep; the random sample rotates past it.
const blobEraseTimeout = 30 * time.Second

// erasureRecheckEvery spaces re-checks of an object hidden under lifecycle erasure: the bucket
// removes it 32 days after the hide, so checking more often only costs listings.
const erasureRecheckEvery = 6 * time.Hour

// drainRun counts one drain of the blob-delete queue.
type drainRun struct {
	Erased     int // erased, and the clear committed
	Pending    int // hidden, data versions left for the bucket's lifecycle: rechecked later
	Invalid    int // the stored address is invalid: kept queued, since absence is not established
	Failed     int // Erase failed or ran out of time: kept queued
	Unstarted  int // left for the next run because the run's context ended
	Unrecorded int // erased, but clearing the group failed: kept queued, so erased again
}

func (r drainRun) incomplete() int { return r.Invalid + r.Failed + r.Unstarted + r.Unrecorded }

func errOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// drainPendingBlobDeletes works through the durable blob-delete queue: erasures' blobs, staged
// removals, expired upload intents and late uploads. An entry is cleared only once its object is
// confirmed absent (lifecycle erasure: hidden entries are deferred until the bucket removed them).
// Each entry is tried on its own: successes are cleared in groups of sweepCheckpointEvery under
// a bounded context of their own, so a slow entry or the end of the run's budget never discards
// finished erases; failures and invalid addresses stay queued; and once ctx ends no further
// erase starts. The batch is a random sample, so an entry that keeps failing cannot hold back
// the others.
func (s *Server) drainPendingBlobDeletes(ctx context.Context, now time.Time) (drainRun, error) {
	refs, err := s.store.Chat().DuePendingBlobDeletes(ctx, 500, now, 10*time.Minute)
	if err != nil {
		return drainRun{}, err
	}
	return s.processBlobDeletes(ctx, refs, now)
}

// processBlobDeletes erases due queued deletes one by one within ctx (see drainPendingBlobDeletes).
func (s *Server) processBlobDeletes(ctx context.Context, refs []store.BlobRef, now time.Time) (drainRun, error) {
	var run drainRun
	if len(refs) == 0 || s.blobs == nil {
		return run, nil
	}
	var done, waiting []store.BlobRef
	var failed []error
	flush := func() {
		if len(done)+len(waiting) == 0 {
			return
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepCheckpointTimeout)
		defer cancel()
		if len(done) > 0 {
			if err := s.store.Chat().ClearPendingBlobDeletes(cctx, done); err != nil {
				run.Unrecorded += len(done)
				failed = append(failed, err)
			} else {
				run.Erased += len(done)
			}
		}
		if len(waiting) > 0 {
			if err := s.store.Chat().DeferPendingBlobDeletes(cctx, waiting, now.Add(erasureRecheckEvery)); err != nil {
				run.Unrecorded += len(waiting)
				failed = append(failed, err)
			} else {
				run.Pending += len(waiting)
			}
		}
		done, waiting = done[:0], waiting[:0]
	}
	for i, ref := range refs {
		if ctx.Err() != nil {
			run.Unstarted = len(refs) - i
			break
		}
		limit := blobEraseTimeout
		if s.blobEraseLimit > 0 {
			limit = s.blobEraseLimit
		}
		ictx, cancel := context.WithTimeout(ctx, limit)
		err := s.eraseWithin(ictx, ref)
		cancel()
		switch {
		case errors.Is(err, blobs.ErrErasurePending):
			waiting = append(waiting, ref)
			if len(waiting) >= sweepCheckpointEvery {
				flush()
			}
		case errors.Is(err, blobs.ErrInvalidKey):
			run.Invalid++
		case err != nil:
			run.Failed++
			failed = append(failed, err)
		default:
			done = append(done, ref)
			if len(done) >= sweepCheckpointEvery {
				flush()
			}
		}
	}
	flush()
	return run, errors.Join(failed...)
}

// eraseWithin erases one blob within ctx when the backend can be bounded (object storage).
func (s *Server) eraseWithin(ctx context.Context, ref store.BlobRef) error {
	if e, ok := s.blobs.(blobs.ContextEraser); ok {
		return e.EraseContext(ctx, ref.TenantID, ref.Key)
	}
	return s.blobs.Erase(ref.TenantID, ref.Key)
}

// uploadSettle bounds how long after an org's deletion an upload that began before it may still
// publish its object: the longest upload and commit window, plus one object write that outlives
// its request. New uploads are refused once the org is deleted (QueueUploadIntent).
var uploadSettle = attachmentUploadDeadline(config.MaxAllowedUploadBytes) + attachmentCommitGrace + blobs.ObjectOpTimeout + time.Minute

// purgeRetryEvery spaces a deleted org's purge checks while its queued deletes drain; the
// bucket's lifecycle is waited for at erasureRecheckEvery instead.
const purgeRetryEvery = 15 * time.Minute

// PurgeDeletedOrgs deletes the data of every due deleted org not purged yet (multi mode), one org
// at a time; held re-checks the job's lease before each step, and a lost renewal ends that org's
// attempt, so two replicas never purge the same org. Per org (purgeTenant): a first run that only has its
// sessions ended (StartTenantPurge), then its rows, then, once
// uploads begun before the deletion have settled, its whole prefix (orphans and late uploads
// included) on every attempt, then, once that prefix is confirmed empty and every queued blob
// delete of the org has finished on its own, its SFU cleanup and MarkTenantPurged, which
// completes the org's pending erasures and records the purge only if the queue is still empty. An org that is not ready (uploads settling, queued
// deletes, objects awaiting the bucket's lifecycle, an unknown or invalid storage address) is
// deferred on its own; one whose step failed is retried next run. Either way the job moves on to
// the next org.
func (s *Server) PurgeDeletedOrgs(ctx context.Context, held func() bool) error {
	if !s.config.Tenancy.IsMultiTenant() || s.store == nil {
		return nil
	}
	chat := s.store.Chat()
	ids, err := chat.DuePurgeTenants(ctx, time.Now())
	if err != nil {
		return err
	}
	var failed []error
	for _, id := range ids {
		if id == store.DefaultTenantID || (s.config.Tenancy.StaffOrgID != "" && id == s.config.Tenancy.StaffOrgID) {
			_ = s.store.Audit().LogAudit(ctx, &store.AuditRecord{
				Action:   "tenancy.staff_org_purge_refused",
				Resource: id,
			})
			continue
		}
		if !held() || ctx.Err() != nil {
			break
		}
		wait, why, err := s.purgeTenant(ctx, id, held)
		if err != nil {
			// This org alone failed; the next run retries it and the rest continue now.
			failed = append(failed, err)
			continue
		}
		if wait > 0 {
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepCheckpointTimeout)
			if err := chat.DeferTenantPurge(dctx, id, time.Now().Add(wait)); err != nil {
				failed = append(failed, err)
			}
			cancel()
			log.Printf("[TENANCY] org purge deferred %s: %s", wait.Round(time.Minute), why)
		}
	}
	return errors.Join(failed...)
}

// purgeTenant runs one org's purge as far as it can. It returns how long to wait before the next
// attempt (zero once purged, or when the lease was lost) and why.
//
// The invariant: MarkTenantPurged runs only directly after this attempt's own successful prefix
// delete (delete mode) or a listing that found no data version left (lifecycle mode), with the
// lease held at every step and the org's delete queue empty. Any lost renewal ends the attempt,
// and nothing else (no earlier run, no bookkeeping, no missing backend) stands in for that
// confirmation. MarkTenantPurged re-checks the queue in its own transaction.
func (s *Server) purgeTenant(ctx context.Context, id string, held func() bool) (time.Duration, string, error) {
	chat := s.store.Chat()
	now := time.Now()
	// The first run goes no further: the org's sessions have to end first (ErrRevocationPending).
	started, err := chat.StartTenantPurge(ctx, id, now)
	if err != nil {
		return 0, "", err
	}
	for {
		if !held() {
			return 0, "", nil
		}
		refs, err := chat.PurgeAttachmentBatch(ctx, id, 200)
		if errors.Is(err, store.ErrRevocationPending) {
			awaitRevocation(id, now.Sub(started))
			return 0, "", nil
		} else if err != nil {
			return 0, "", err
		}
		if len(refs) == 0 {
			break
		}
		// Rows only: the prefix step removes or hides every object of the org.
		if err := chat.DeleteAttachmentRows(ctx, id, refs); err != nil {
			return 0, "", err
		}
	}
	if !held() {
		return 0, "", nil
	}
	if err := chat.PurgeTenantRows(ctx, id); errors.Is(err, store.ErrRevocationPending) {
		awaitRevocation(id, now.Sub(started))
		return 0, "", nil
	} else if err != nil {
		return 0, "", err
	}
	settle := uploadSettle
	if s.purgeSettle != 0 {
		settle = s.purgeSettle
	}
	if settled := started.Add(settle); now.Before(settled) {
		return settled.Sub(now), "uploads begun before the deletion may still publish", nil
	}
	if s.blobs == nil {
		return erasureRecheckEvery, "no object store to confirm the org's objects gone", nil
	}
	if !held() {
		return 0, "", nil
	}
	// Every attempt lists (and hides or deletes) the whole prefix, even while queued deletes drain,
	// so no current object of the org waits for them.
	var prefixErr error
	if d, ok := s.blobs.(blobs.ContextPrefixDeleter); ok {
		prefixErr = d.DeletePrefixContext(ctx, id)
	} else {
		prefixErr = s.blobs.DeletePrefix(id)
	}
	switch {
	case errors.Is(prefixErr, blobs.ErrErasurePending):
		return erasureRecheckEvery, "objects hidden, waiting for the bucket's lifecycle", nil
	case errors.Is(prefixErr, blobs.ErrUnknownCell), errors.Is(prefixErr, blobs.ErrInvalidKey):
		return erasureRecheckEvery, "the org's storage address is unknown or invalid", nil
	case prefixErr != nil:
		return 0, "", prefixErr
	}
	queued, err := chat.TenantQueuedBlobDeletes(ctx, id)
	if err != nil {
		return 0, "", err
	}
	if queued > 0 {
		return purgeRetryEvery, "queued blob deletes still running", nil
	}
	if !held() {
		return 0, "", nil
	}
	if s.calls != nil {
		if err := s.calls.DrainCleanup(ctx, id, ""); err != nil {
			return 0, "", err
		}
	}
	if !held() {
		return 0, "", nil
	}
	switch err := chat.MarkTenantPurged(ctx, id); {
	case errors.Is(err, store.ErrObjectCleanupPending):
		return purgeRetryEvery, "a blob delete was queued after the listing", nil
	case errors.Is(err, store.ErrCallCleanupPending):
		return purgeRetryEvery, "SFU cleanup pending", nil
	case err != nil:
		return 0, "", err
	}
	return 0, "", nil
}

// revocationAlertAfter is how long a deleted org may wait for its sessions to end before each purge
// run names it in the log. Every tenancy sync (10 s) retries that.
const revocationAlertAfter = time.Hour

// awaitRevocation reports an org whose sessions have not all been ended age after its purge's
// first run: the purge is left to the next run.
func awaitRevocation(id string, age time.Duration) {
	if age >= revocationAlertAfter {
		log.Printf("[TENANCY] ALERT: deleted org %s has waited %s for its sessions to end; none of its data is purged before that", id, age.Round(time.Minute))
	}
}

// SyncTenancy is the leased tenancy-sync job's tick: incremental, or the daily full read.
func (s *Server) SyncTenancy(ctx context.Context, full bool) error {
	if !s.config.Tenancy.IsMultiTenant() {
		return nil
	}
	err := s.kyidentity.SyncTenancy(ctx, full, false)
	if err == nil {
		s.noteTenancySynced()
	}
	return err
}

// TenancyFullSyncDue reports whether the daily full read is due.
func (s *Server) TenancyFullSyncDue(ctx context.Context) bool {
	return s.config.Tenancy.IsMultiTenant() && s.kyidentity.FullSyncDue(ctx)
}

// StartupTenancySync is the full read every multi-mode replica makes before it serves. It waits
// at most wait while a recent sync is on record, then serves while the read finishes under ctx;
// the channel closes when the read has ended (see sso.KyIdentityClient.StartupSyncWithin).
func (s *Server) StartupTenancySync(ctx context.Context, wait time.Duration) (<-chan struct{}, error) {
	return s.kyidentity.StartupSyncWithin(ctx, wait)
}
