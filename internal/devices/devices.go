package devices

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// ErrPairingNotFound covers unknown, expired and consumed pairings alike, so the anonymous
// verify route reveals nothing about which secrets were ever issued.
var ErrPairingNotFound = errors.New("pairing not found or expired")

type PairingService struct {
	store   store.Store
	appName string
	appURL  string
	clockFn atomic.Pointer[func() time.Time]
}

// SetClock overrides the wall clock used for pairing expiry checks (tests only). Pass nil to reset.
func (s *PairingService) SetClock(fn func() time.Time) {
	if fn == nil {
		s.clockFn.Store(nil)
		return
	}
	s.clockFn.Store(&fn)
}

func (s *PairingService) now() time.Time {
	if fn := s.clockFn.Load(); fn != nil && *fn != nil {
		return (*fn)().UTC()
	}
	return time.Now().UTC()
}

func NewPairingService(st store.Store, appName, appURL string) *PairingService {
	return &PairingService{
		store:   st,
		appName: appName,
		appURL:  appURL,
	}
}

type InitPairingResult struct {
	Secret    string `json:"secret"`
	ExpiresAt int64  `json:"expires_at"`
	QRPayload string `json:"qr_payload"`
}

// InitPairing creates a 90-second pairing carried by a QR code. The anonymous verify route
// accepts only the 24-byte secret: a short typed code could be guessed within the window.
// authenticatedAt is the initiating session's credential time; the paired session inherits it.
// The pairing is refused if user's credential snapshot was revoked since it was read.
func (s *PairingService) InitPairing(ctx context.Context, user *store.User, authenticatedAt time.Time, binding ...store.SSOSession) (*InitPairingResult, error) {
	return s.InitPairingWithCeiling(ctx, user, authenticatedAt, time.Time{}, binding...)
}

// InitPairingWithCeiling creates a 90-second pairing carrying both authenticatedAt (step-up
// credential time) and parentHardExpiresAt (the initiating session's absolute deadline so the
// paired session can never outlive its parent).
func (s *PairingService) InitPairingWithCeiling(ctx context.Context, user *store.User, authenticatedAt, parentHardExpiresAt time.Time, binding ...store.SSOSession) (*InitPairingResult, error) {
	secret := crypto.RandomHex(24)
	now := s.now()
	expiresAt := now.Add(90 * time.Second)

	pairing := &store.DevicePairing{
		Secret:              secret,
		UserID:              user.ID,
		Status:              "pending",
		CreatedAt:           now,
		ExpiresAt:           expiresAt,
		AuthenticatedAt:     authenticatedAt,
		ParentHardExpiresAt: parentHardExpiresAt,
	}

	if len(binding) > 0 {
		pairing.SSOSession = binding[0]
	}
	if err := s.store.Devices().CreatePairing(ctx, pairing, user.PasswordHash); err != nil {
		return nil, err
	}

	qrData := map[string]any{
		"action":   "ky_pair",
		"app_name": s.appName,
		"app_url":  s.appURL,
		"secret":   secret,
		"expires":  expiresAt.Unix(),
	}
	qrBytes, _ := json.Marshal(qrData)

	return &InitPairingResult{
		Secret:    secret,
		ExpiresAt: expiresAt.Unix(),
		QRPayload: string(qrBytes),
	}, nil
}

// VerifyPairing redeems the QR secret from a client device.
// allow runs before the pairing is consumed, so its refusal or error leaves the pairing usable.
func (s *PairingService) VerifyPairing(ctx context.Context, secret, deviceName, platform, pushToken string, allow func(context.Context, *store.User) error) (*store.DevicePairing, *store.User, error) {
	pairing, err := s.store.Devices().GetPairingBySecret(ctx, secret)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrPairingExpired) {
			return nil, nil, ErrPairingNotFound
		}
		return nil, nil, err
	}
	if s.now().After(pairing.ExpiresAt) || pairing.Status != "pending" {
		return nil, nil, ErrPairingNotFound
	}
	// Carry the pre-consumption credential snapshot through session issuance.
	user, err := s.store.Users().GetUserByID(ctx, pairing.UserID)
	if err != nil || user.Status != "active" || user.MustChangePassword {
		return nil, nil, ErrPairingNotFound
	}
	if allow != nil {
		if err := allow(ctx, user); err != nil {
			return nil, nil, err
		}
	}
	if err := s.store.Devices().ConsumePairing(ctx, pairing.Secret, deviceName, platform, pushToken); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, ErrPairingNotFound
		}
		return nil, nil, err
	}

	pairing.DeviceName = deviceName
	pairing.Platform = platform
	pairing.PushToken = pushToken
	pairing.Status = "consumed"

	return pairing, user, nil
}

// PollPairingStatus checks if a pending pairing session has been approved by the device.
func (s *PairingService) PollPairingStatus(ctx context.Context, secret string) (*store.DevicePairing, error) {
	pairing, err := s.store.Devices().GetPairingBySecret(ctx, secret)
	if err != nil {
		return nil, err
	}
	return pairing, nil
}
