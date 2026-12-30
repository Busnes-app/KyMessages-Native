package api

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/e2eeid"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// End-to-end encryption key server (docs/superpowers/specs/2026-11-22-e2ee-design.md §9). The
// server stores public keys and relays Olm ciphertext; it never sees a private key or plaintext.
// It checks signatures only to refuse garbage early: clients verify everything themselves.
const (
	e2eeMaxKeysPerUpload = 100
	e2eeMaxStoredKeys    = 100
	e2eeMaxBatch         = 100
	e2eeMaxContent       = 64 << 10
	// Unacknowledged mail one sender may hold queued for one device (Daybreak DB-H3, H6).
	e2eeMailPerSender      = 500
	e2eeMailBytesPerSender = 4 << 20
	e2eeMailboxPage        = 100
	// E2EEMailboxTTL is how long undelivered to-device mail is kept.
	E2EEMailboxTTL = 30 * 24 * time.Hour
)

// One caller takes at most e2eeClaimLimit one-time keys of one device per e2eeClaimWindow. A client
// claims once per device it has no Olm session with, so only a caller that keeps starting anew
// reaches it.
const (
	e2eeClaimLimit  = 10
	e2eeClaimWindow = 24 * time.Hour
)

// e2eeLimit is its own budget: key queries, claims and mailbox fetches and acks follow every
// room join and WebSocket wake, and must not spend the user's chat-write budget.
var e2eeLimit = chatLimit{scope: "e2ee:", perMinute: 600, localOnly: true}

var (
	e2eeDeviceID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	e2eeKeyID    = regexp.MustCompile(`^[A-Za-z0-9+/_-]{1,64}$`)
	e2eeMsgType  = regexp.MustCompile(`^[a-z0-9._]{1,64}$`)
)

// E2EEDeviceSigned and E2EEOneTimeKeySigned are the exact strings a device signs with its
// Ed25519 key; clients build and verify the same strings.
func E2EEDeviceSigned(userID, deviceID, curve, ed string) string {
	return "kymessages.device.v1\n" + userID + "\n" + deviceID + "\n" + curve + "\n" + ed
}

func E2EEOneTimeKeySigned(userID, deviceID, keyID, key string) string {
	return "kymessages.otk.v1\n" + userID + "\n" + deviceID + "\n" + keyID + "\n" + key
}

// e2eeKey decodes an unpadded base64 32-byte public key, as vodozemac writes them.
func e2eeKey(s string) ([]byte, bool) {
	b, err := e2eeid.DecodeB64(s)
	return b, err == nil && len(b) == 32
}

func e2eeSigned(edKey, message, signature string) bool {
	pub, ok := e2eeKey(edKey)
	sig, err := e2eeid.DecodeB64(signature)
	return ok && err == nil && len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, []byte(message), sig)
}

// e2eeCaller is the authenticated user and their tenant, or false after writing the refusal.
func (s *Server) e2eeCaller(w http.ResponseWriter, r *http.Request) (*store.User, string, bool) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return nil, "", false
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return nil, "", false
	}
	return user, tenantID, s.allowChatAction(w, user.ID, e2eeLimit)
}

// ownDevice loads the caller's device, writing 404 when it is not theirs.
func (s *Server) ownDevice(w http.ResponseWriter, r *http.Request, user *store.User, deviceID string) (*store.E2EEDevice, bool) {
	d, err := s.store.E2EE().GetDevice(r.Context(), user.ID, deviceID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Unknown device")
		return nil, false
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load device")
		return nil, false
	}
	return d, true
}

type e2eeKeyJSON struct {
	KeyID     string `json:"key_id"`
	Key       string `json:"key"`
	Signature string `json:"signature"`
}

// POST /api/v1/keys/upload registers the caller's device (its identity keys never change) and
// adds signed one-time keys and a fallback key.
func (s *Server) handleE2EEUpload(w http.ResponseWriter, r *http.Request) {
	user, tenantID, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		DeviceID   string `json:"device_id"`
		DeviceKeys *struct {
			Curve25519 string `json:"curve25519"`
			Ed25519    string `json:"ed25519"`
			Signature  string `json:"signature"`
			// A bot device's X-Wing key (E7), which its owner's list then vouches for.
			XWingKey string `json:"xwing_key"`
		} `json:"device_keys"`
		OneTimeKeys []e2eeKeyJSON `json:"one_time_keys"`
		FallbackKey *e2eeKeyJSON  `json:"fallback_key"`
	}
	// Strict: an upload carrying any other field (a private key by mistake) is refused.
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || !e2eeDeviceID.MatchString(req.DeviceID) || len(req.OneTimeKeys) > e2eeMaxKeysPerUpload {
		s.writeError(w, http.StatusBadRequest, "Invalid key upload")
		return
	}
	ctx := r.Context()
	var dev *store.E2EEDevice
	if k := req.DeviceKeys; k != nil {
		_, curveOK := e2eeKey(k.Curve25519)
		if !curveOK || !e2eeSigned(k.Ed25519, E2EEDeviceSigned(user.ID, req.DeviceID, k.Curve25519, k.Ed25519), k.Signature) {
			s.writeError(w, http.StatusBadRequest, "Device keys are not validly self-signed")
			return
		}
		// A person's device gets its X-Wing key with its master cross-signature (v3) instead.
		if k.XWingKey != "" {
			b, err := e2eeid.DecodeB64(k.XWingKey)
			if _, perr := xwing.ParsePublicKey(b); err != nil || perr != nil || !strings.HasPrefix(user.ID, "bot_") {
				s.writeError(w, http.StatusBadRequest, "Invalid X-Wing key")
				return
			}
		}
		dev = &store.E2EEDevice{TenantID: tenantID, UserID: user.ID, DeviceID: req.DeviceID, Curve25519: k.Curve25519, Ed25519: k.Ed25519, Signature: k.Signature, XWingKey: k.XWingKey}
		switch err := s.store.E2EE().UpsertDevice(ctx, dev); {
		case errors.Is(err, store.ErrE2EEKeyMismatch):
			s.writeError(w, http.StatusConflict, "Device keys conflict with an existing device")
			return
		case err != nil:
			s.writeError(w, http.StatusInternalServerError, "Failed to register device")
			return
		}
	} else if dev, ok = s.ownDevice(w, r, user, req.DeviceID); !ok {
		return
	}
	if dev.TenantID != tenantID {
		s.writeError(w, http.StatusNotFound, "Unknown device")
		return
	}
	keys := make([]store.E2EEOneTimeKey, 0, len(req.OneTimeKeys)+1)
	add := func(k e2eeKeyJSON, fallback bool) bool {
		_, okKey := e2eeKey(k.Key)
		if !e2eeKeyID.MatchString(k.KeyID) || !okKey || !e2eeSigned(dev.Ed25519, E2EEOneTimeKeySigned(user.ID, dev.DeviceID, k.KeyID, k.Key), k.Signature) {
			return false
		}
		keys = append(keys, store.E2EEOneTimeKey{KeyID: k.KeyID, Key: k.Key, Signature: k.Signature, Fallback: fallback})
		return true
	}
	for _, k := range req.OneTimeKeys {
		if !add(k, false) {
			s.writeError(w, http.StatusBadRequest, "One-time keys must be validly signed by the device")
			return
		}
	}
	if req.FallbackKey != nil && !add(*req.FallbackKey, true) {
		s.writeError(w, http.StatusBadRequest, "The fallback key must be validly signed by the device")
		return
	}
	err := s.store.E2EE().AddOneTimeKeys(ctx, user.ID, dev.DeviceID, keys, e2eeMaxStoredKeys)
	if errors.Is(err, store.ErrE2EETooManyKeys) {
		s.writeError(w, http.StatusBadRequest, "Too many one-time keys stored for this device")
		return
	}
	var count int
	var fallback bool
	if err == nil {
		count, err = s.store.E2EE().CountOneTimeKeys(ctx, user.ID, dev.DeviceID)
	}
	if err == nil {
		fallback, err = s.store.E2EE().HasFallbackKey(ctx, user.ID, dev.DeviceID)
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to store keys")
		return
	}
	// A device with no live fallback key (none yet, or retired by a restore) must upload a new one.
	s.writeJSON(w, http.StatusOK, map[string]any{"one_time_key_count": count, "has_fallback_key": fallback})
}

type e2eeDeviceJSON struct {
	DeviceID   string `json:"device_id"`
	Curve25519 string `json:"curve25519"`
	Ed25519    string `json:"ed25519"`
	Signature  string `json:"signature"`
	// The current master key's cross-signature; absent until the device is verified.
	MasterSignature string `json:"master_signature,omitempty"`
	// The X-Wing key that cross-signature covers (kymessages.device.v3, E7), with it only.
	XWingKey string `json:"xwing_key,omitempty"`
}

// POST /api/v1/keys/query lists the devices and master keys of users in the caller's
// organization, which it names as tenant_id (the org every signed statement binds). Anyone
// else has no devices and no master key, exactly like a user who has never set up encryption.
func (s *Server) handleE2EEQuery(w http.ResponseWriter, r *http.Request) {
	caller, tenantID, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.UserIDs) == 0 || len(req.UserIDs) > e2eeMaxBatch {
		s.writeError(w, http.StatusBadRequest, "Name 1 to 100 users")
		return
	}
	devs, err := s.store.E2EE().ListDevices(r.Context(), tenantID, req.UserIDs)
	var masters []store.E2EEMasterKey
	if err == nil {
		masters, err = s.store.E2EE().ListMasterKeys(r.Context(), tenantID, req.UserIDs)
	}
	var bots map[string]e2eeBotDevicesJSON
	var botEpochs map[string]int64
	var owners []store.E2EEMasterKey
	if err == nil {
		bots, botEpochs, owners, err = s.botLists(r, tenantID, caller.ID, req.UserIDs)
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load devices")
		return
	}
	// A bot's owner's master key comes with its list, so a client can check the owner's signature.
	masters = append(masters, owners...)
	version := map[string]int64{}
	masterOut := map[string]e2eeMasterJSON{}
	for i := range masters {
		masterOut[masters[i].UserID] = masterJSON(&masters[i])
		version[masters[i].UserID] = masters[i].Version
	}
	out := make(map[string][]e2eeDeviceJSON, len(req.UserIDs))
	for _, id := range req.UserIDs {
		out[id] = []e2eeDeviceJSON{}
	}
	for _, d := range devs {
		j := e2eeDeviceJSON{DeviceID: d.DeviceID, Curve25519: d.Curve25519, Ed25519: d.Ed25519, Signature: d.Signature}
		// Only a signature by the current master key counts; a reset leaves none.
		if v, ok := version[d.UserID]; ok && d.MasterVersion == v {
			j.MasterSignature = d.MasterSignature
			j.XWingKey = d.XWingKey
		}
		// A bot device's key, as it uploaded it: only its owner's signed list vouches for it.
		if strings.HasPrefix(d.UserID, "bot_") {
			j.XWingKey = d.XWingKey
		}
		out[d.UserID] = append(out[d.UserID], j)
	}
	resp := map[string]any{"tenant_id": tenantID, "devices": out, "master_keys": masterOut}
	if len(bots) > 0 {
		resp["bot_devices"] = bots
	}
	if len(botEpochs) > 0 {
		resp["bot_epochs"] = botEpochs
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// POST /api/v1/keys/claim takes one one-time key per named device, to start Olm sessions;
// a device named twice yields one key. Past e2eeClaimLimit the caller gets the device's
// fallback key and its one-time keys stay for others.
func (s *Server) handleE2EEClaim(w http.ResponseWriter, r *http.Request) {
	user, tenantID, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		Devices []struct {
			UserID   string `json:"user_id"`
			DeviceID string `json:"device_id"`
		} `json:"devices"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Devices) == 0 || len(req.Devices) > e2eeMaxBatch {
		s.writeError(w, http.StatusBadRequest, "Name 1 to 100 devices")
		return
	}
	type claimed struct {
		UserID   string `json:"user_id"`
		DeviceID string `json:"device_id"`
		e2eeKeyJSON
		Fallback bool `json:"fallback"`
	}
	out := []claimed{}
	seen := make(map[store.E2EEDeviceRef]struct{}, len(req.Devices))
	unique := make([]store.E2EEDeviceRef, 0, len(req.Devices))
	for _, want := range req.Devices {
		// One key per device per request: repeating a device must not drain its one-time keys.
		ref := store.E2EEDeviceRef{UserID: want.UserID, DeviceID: want.DeviceID}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		unique = append(unique, ref)
	}
	ctx := r.Context()
	devices, err := s.store.E2EE().GetDevices(ctx, tenantID, unique)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to claim keys")
		return
	}
	otherUsers := make([]string, 0, len(devices))
	seenUsers := make(map[string]struct{}, len(devices))
	for _, ref := range unique {
		if devices[ref] == nil || ref.UserID == user.ID {
			continue
		}
		if _, dup := seenUsers[ref.UserID]; !dup {
			seenUsers[ref.UserID] = struct{}{}
			otherUsers = append(otherUsers, ref.UserID)
		}
	}
	var shared map[string]bool
	if len(otherUsers) > 0 {
		shared, err = s.store.Chat().SharesRoomWithUsers(ctx, tenantID, user.ID, otherUsers)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to claim keys")
			return
		}
	}
	for _, ref := range unique {
		if devices[ref] == nil {
			continue // missing or another org's device reads as no device
		}
		if ref.UserID != user.ID && !shared[ref.UserID] {
			continue // a colleague who shares no room with the caller reads as no device
		}
		take := s.store.E2EE().ClaimOneTimeKey
		if !s.keyClaims.allow("e2ee-claim:"+user.ID+":"+ref.UserID+":"+ref.DeviceID, e2eeClaimLimit, e2eeClaimWindow) {
			// Still a usable key, so no message is held up. A device without one (its next upload is
			// told to bring it) is skipped for this caller only: its one-time keys stay for others.
			take = s.store.E2EE().FallbackKey
		}
		k, err := take(ctx, ref.UserID, ref.DeviceID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to claim keys")
			return
		}
		out = append(out, claimed{ref.UserID, ref.DeviceID, e2eeKeyJSON{k.KeyID, k.Key, k.Signature}, k.Fallback})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

// PUT /api/v1/to-device relays opaque messages (Olm ciphertext) from the caller's device to
// devices in the caller's organization, and wakes their WebSockets.
func (s *Server) handleE2EESendToDevice(w http.ResponseWriter, r *http.Request) {
	user, tenantID, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		DeviceID string `json:"device_id"`
		Messages []struct {
			UserID   string `json:"user_id"`
			DeviceID string `json:"device_id"`
			Type     string `json:"type"`
			Content  string `json:"content"`
		} `json:"messages"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 || len(req.Messages) > e2eeMaxBatch {
		s.writeError(w, http.StatusBadRequest, "Send 1 to 100 messages")
		return
	}
	sender, ok := s.ownDevice(w, r, user, req.DeviceID)
	if !ok {
		return
	}
	// New mail only from a device on its user's current signed list (spec §8): mail it sent while
	// listed stays deliverable, but a removed device cannot send more.
	if listed, err := s.deviceListed(r, tenantID, user.ID, sender); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load the device list")
		return
	} else if !listed {
		s.writeError(w, http.StatusForbidden, "This device is not on its signed device list")
		return
	}
	refs := make([]store.E2EEDeviceRef, 0, len(req.Messages))
	otherUsers := make([]string, 0, len(req.Messages))
	seenOther := make(map[string]struct{}, len(req.Messages))
	for _, m := range req.Messages {
		if !e2eeMsgType.MatchString(m.Type) || m.Content == "" || len(m.Content) > e2eeMaxContent {
			s.writeError(w, http.StatusBadRequest, "Invalid message")
			return
		}
		refs = append(refs, store.E2EEDeviceRef{UserID: m.UserID, DeviceID: m.DeviceID})
		if m.UserID != user.ID {
			if _, dup := seenOther[m.UserID]; !dup {
				seenOther[m.UserID] = struct{}{}
				otherUsers = append(otherUsers, m.UserID)
			}
		}
	}
	ctx := r.Context()
	devices, err := s.store.E2EE().GetDevices(ctx, tenantID, refs)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load device")
		return
	}
	var shared map[string]bool
	if len(otherUsers) > 0 {
		shared, err = s.store.Chat().SharesRoomWithUsers(ctx, tenantID, user.ID, otherUsers)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to check rooms")
			return
		}
	}
	msgs := make([]store.E2EEToDevice, 0, len(req.Messages))
	seenRecipient := make(map[string]struct{}, len(req.Messages))
	recipientOrder := make([]string, 0, len(req.Messages))
	for _, m := range req.Messages {
		ref := store.E2EEDeviceRef{UserID: m.UserID, DeviceID: m.DeviceID}
		if devices[ref] == nil {
			s.writeError(w, http.StatusNotFound, "Unknown recipient device")
			return
		}
		// Room keys go only to people the sender shares a room with (Daybreak DB-M1, DB-H3).
		if m.UserID != user.ID && !shared[m.UserID] {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "You share no room with this recipient", "code": "no_shared_room"})
			return
		}
		msgs = append(msgs, store.E2EEToDevice{TenantID: tenantID, RecipientUserID: m.UserID, RecipientDeviceID: m.DeviceID,
			SenderUserID: user.ID, SenderDeviceID: sender.DeviceID,
			SenderCurve25519: sender.Curve25519, SenderEd25519: sender.Ed25519, SenderSignature: sender.Signature, SenderMasterSignature: sender.MasterSignature, SenderXWingKey: sender.XWingKey,
			Type: m.Type, Content: m.Content})
		if _, dup := seenRecipient[m.UserID]; !dup {
			seenRecipient[m.UserID] = struct{}{}
			recipientOrder = append(recipientOrder, m.UserID)
		}
	}
	if err := s.store.E2EE().SendToDeviceCapped(ctx, msgs, e2eeMailPerSender, e2eeMailBytesPerSender); errors.Is(err, store.ErrMailboxFull) {
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too much unread mail for this device", "code": "mailbox_full"})
		return
	} else if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to send")
		return
	}
	for _, id := range recipientOrder {
		_ = s.chatHub.PublishUser(ctx, id, chat.Event{Type: chat.EventToDevice, UserID: id})
	}
	s.writeJSON(w, http.StatusOK, map[string]int{"sent": len(msgs)})
}

// deviceListed says whether d is on userID's current signed list: a person's device list, or
// for a bot the list its owner signed, with the same keys.
func (s *Server) deviceListed(r *http.Request, tenantID, userID string, d *store.E2EEDevice) (bool, error) {
	if strings.HasPrefix(userID, "bot_") {
		bots, _, _, err := s.botLists(r, tenantID, "", []string{userID})
		return err == nil && slices.ContainsFunc(bots[userID].Devices, func(b e2eeid.BotDevice) bool {
			return b.DeviceID == d.DeviceID && b.Curve25519 == d.Curve25519 && b.Ed25519 == d.Ed25519
		}), err
	}
	ms, err := s.store.E2EE().ListMasterKeys(r.Context(), tenantID, []string{userID})
	if err != nil || len(ms) != 1 {
		return false, err
	}
	var ids []string
	return json.Unmarshal([]byte(ms[0].DeviceList), &ids) == nil && slices.Contains(ids, d.DeviceID), nil
}

// GET /api/v1/to-device?device_id=[&after=] reads the caller's oldest unacknowledged device
// mail, above ID after if given (a client paging past mail it keeps for later).
func (s *Server) handleE2EEToDevice(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	dev, ok := s.ownDevice(w, r, user, r.URL.Query().Get("device_id"))
	if !ok {
		return
	}
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			after = n
		} else {
			s.writeError(w, http.StatusBadRequest, "Invalid after")
			return
		}
	}
	msgs, err := s.store.E2EE().ToDevice(r.Context(), user.ID, dev.DeviceID, after, e2eeMailboxPage)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to read mail")
		return
	}
	type mail struct {
		ID             int64  `json:"id"`
		SenderUserID   string `json:"sender_user_id"`
		SenderDeviceID string `json:"sender_device_id"`
		// The sender device's self-signed keys (and master cross-signature) at send time, so
		// mail from a device signed out since stays verifiable.
		SenderKeys e2eeDeviceJSON `json:"sender_keys"`
		Type       string         `json:"type"`
		Content    string         `json:"content"`
		SentAt     int64          `json:"sent_at"`
	}
	out := make([]mail, len(msgs))
	for i, m := range msgs {
		out[i] = mail{m.ID, m.SenderUserID, m.SenderDeviceID, e2eeDeviceJSON{DeviceID: m.SenderDeviceID, Curve25519: m.SenderCurve25519, Ed25519: m.SenderEd25519, Signature: m.SenderSignature, MasterSignature: m.SenderMasterSignature, XWingKey: m.SenderXWingKey}, m.Type, m.Content, m.CreatedAt.UnixMilli()}
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, map[string]any{"messages": out})
}

// POST /api/v1/to-device/ack deletes the device mail the caller processed, by ID.
func (s *Server) handleE2EEAck(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		DeviceID string  `json:"device_id"`
		IDs      []int64 `json:"ids"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > e2eeMailboxPage {
		s.writeError(w, http.StatusBadRequest, "Invalid acknowledgement")
		return
	}
	dev, ok := s.ownDevice(w, r, user, req.DeviceID)
	if !ok {
		return
	}
	if err := s.store.E2EE().AckToDevice(r.Context(), user.ID, dev.DeviceID, req.IDs); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to acknowledge")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/keys/devices/{id} removes one of the caller's devices with its keys and mail.
func (s *Server) handleE2EEDeleteDevice(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.e2eeCaller(w, r)
	if !ok {
		return
	}
	err := s.store.E2EE().DeleteDevice(r.Context(), user.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Unknown device")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to remove device")
		return
	}
	s.audit(r.Context(), user.ID, r, "e2ee.device_removed", r.PathValue("id"), "")
	w.WriteHeader(http.StatusNoContent)
}
