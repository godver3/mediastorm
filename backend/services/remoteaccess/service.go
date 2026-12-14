package remoteaccess

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrInviteNotFound           = errors.New("remote access invite not found")
	ErrInviteExpired            = errors.New("remote access invite has expired")
	ErrInviteUsed               = errors.New("remote access invite has already been used")
	ErrInviteRevoked            = errors.New("remote access invite has been revoked")
	ErrInvalidToken             = errors.New("invalid remote access invite token")
	ErrInvalidPeerID            = errors.New("invalid remote access peer id")
	ErrInvalidPairingCredential = errors.New("invalid remote access pairing credential")
)

const (
	DefaultInviteExpiration = 24 * time.Hour
	MaxInviteExpiration     = 30 * 24 * time.Hour
)

type HostManager interface {
	Ensure(ctx context.Context) (string, error)
	Stop(ctx context.Context) error
	Status(ctx context.Context) models.RemoteAccessStatus
}

// RendezvousPublisher is an optional capability implemented by hosts that publish
// connection codes to the public DHT, letting clients resolve an invite without a
// reachable backend URL. When the host implements it, the service mirrors the set of
// active connection codes into the returned file path whenever invites change, and the
// host watches that file to keep a DHT record live for each code.
type RendezvousPublisher interface {
	RendezvousFilePath() string
}

// RendezvousImmediatePublisher is implemented by hosts that can publish records on
// demand. The background host publisher still refreshes records; this fast path makes a
// freshly created code usable immediately and gives us clearer logging when publishing
// fails.
type RendezvousImmediatePublisher interface {
	PublishRendezvousRecords(ctx context.Context, codes []string, invite string) error
}

type CreateInviteRequest struct {
	PeerName  string
	ExpiresIn time.Duration
}

type SyncSummary struct {
	Active  int
	Started bool
	Stopped bool
	Updated int
}

type Service struct {
	invites  datastore.RemoteAccessInviteRepository
	pairings datastore.RemoteAccessPairingRepository
	host     HostManager
	now      func() time.Time
}

func NewService(invites datastore.RemoteAccessInviteRepository, host HostManager, pairings ...datastore.RemoteAccessPairingRepository) *Service {
	service := &Service{
		invites: invites,
		host:    host,
		now:     func() time.Time { return time.Now().UTC() },
	}
	if len(pairings) > 0 {
		service.pairings = pairings[0]
	}
	return service
}

func (s *Service) Status(ctx context.Context) models.RemoteAccessStatus {
	status := models.RemoteAccessStatus{
		Enabled:  false,
		Running:  false,
		Provider: "iroh",
		State:    "not_configured",
	}
	if s.host != nil {
		status = s.host.Status(ctx)
	}
	invites, err := s.invites.List(ctx)
	if err == nil {
		status.ActiveInvites = countActiveInvites(invites, s.now())
	}
	return status
}

func (s *Service) CreateInvite(ctx context.Context, createdBy string, req CreateInviteRequest) (models.RemoteAccessInvite, error) {
	createdBy = strings.TrimSpace(createdBy)
	if createdBy == "" {
		return models.RemoteAccessInvite{}, fmt.Errorf("created by account id is required")
	}
	if s.host == nil {
		return models.RemoteAccessInvite{}, errors.New("iroh host manager not configured")
	}
	expiresIn := req.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = DefaultInviteExpiration
	}
	if expiresIn > MaxInviteExpiration {
		expiresIn = MaxInviteExpiration
	}

	irohInvite, err := s.host.Ensure(ctx)
	if err != nil {
		return models.RemoteAccessInvite{}, err
	}
	token, err := generateToken()
	if err != nil {
		return models.RemoteAccessInvite{}, err
	}
	now := s.now()
	inv := models.RemoteAccessInvite{
		ID:             uuid.NewString(),
		TokenHash:      HashInviteToken(token),
		ConnectionCode: token,
		IrohInvite:     irohInvite,
		CreatedBy:      createdBy,
		PeerName:       strings.TrimSpace(req.PeerName),
		ExpiresAt:      now.Add(expiresIn),
		CreatedAt:      now,
	}
	if err := s.invites.Create(ctx, &inv); err != nil {
		return models.RemoteAccessInvite{}, err
	}
	// Best-effort: the host re-reads the file on a timer and Supervise rewrites it
	// every minute, so a transient failure here self-heals.
	s.trySyncRendezvousCodes(ctx)
	s.tryPublishRendezvousCodes(ctx, []string{inv.ConnectionCode}, irohInvite)
	inv.Token = token
	return inv, nil
}

func (s *Service) ListInvites(ctx context.Context) ([]models.RemoteAccessInvite, error) {
	invites, err := s.invites.List(ctx)
	if err != nil {
		return nil, err
	}
	var lastSeen map[string]*time.Time
	if s.pairings != nil {
		if pairings, err := s.pairings.List(ctx); err == nil {
			lastSeen = make(map[string]*time.Time, len(pairings))
			for _, p := range pairings {
				lastSeen[p.PeerID] = p.LastAuthenticatedAt
			}
		}
	}
	for i := range invites {
		invites[i].Token = ""
		if invites[i].UsedByPeerID != "" {
			invites[i].LastSeenAt = lastSeen[invites[i].UsedByPeerID]
		}
	}
	return invites, nil
}

// lastSeenWriteInterval throttles last_authenticated_at writes: every proxied
// request is authorized, but the admin UI only needs minute-level freshness.
const lastSeenWriteInterval = time.Minute

// touchPairing records that the paired device just reached the host over Iroh.
// Failures are logged and never block the request.
func (s *Service) touchPairing(ctx context.Context, pairing *models.RemoteAccessPairing) {
	now := s.now()
	if pairing.LastAuthenticatedAt != nil && now.Sub(*pairing.LastAuthenticatedAt) < lastSeenWriteInterval {
		return
	}
	toucher, ok := s.pairings.(datastore.RemoteAccessPairingToucher)
	if !ok {
		return
	}
	pairing.LastAuthenticatedAt = &now
	if err := toucher.TouchLastAuthenticated(ctx, pairing.PeerID, now); err != nil {
		log.Printf("[remote-access] record last seen for peer failed: %v", err)
	}
}

func (s *Service) RevokeInvite(ctx context.Context, id string) error {
	inv, err := s.invites.Get(ctx, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if inv == nil {
		return ErrInviteNotFound
	}
	now := s.now()
	if s.pairings != nil && inv.UsedByPeerID != "" {
		pairing, err := s.pairings.GetByPeerID(ctx, inv.UsedByPeerID)
		if err != nil {
			return err
		}
		if pairing != nil && pairing.InviteID != nil && *pairing.InviteID == inv.ID && pairing.RevokedAt == nil {
			pairing.RevokedAt = &now
			if err := s.pairings.Update(ctx, pairing); err != nil {
				return err
			}
		}
	}
	inv.RevokedAt = &now
	if err := s.invites.Update(ctx, inv); err != nil {
		return err
	}
	_, err = s.Supervise(ctx)
	return err
}

// RevokePeer revokes every claimed invite associated with a paired device.
// A device can have more than one historical invite, so revoking only the row
// selected in the UI could otherwise leave another pairing active.
func (s *Service) RevokePeer(ctx context.Context, peerID string) (int, error) {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return 0, ErrInviteNotFound
	}
	invites, err := s.invites.List(ctx)
	if err != nil {
		return 0, err
	}
	now := s.now()
	count := 0
	if s.pairings != nil {
		pairing, err := s.pairings.GetByPeerID(ctx, peerID)
		if err != nil {
			return 0, err
		}
		if pairing != nil && pairing.RevokedAt == nil {
			pairing.RevokedAt = &now
			if err := s.pairings.Update(ctx, pairing); err != nil {
				return 0, err
			}
		}
	}
	for i := range invites {
		inv := &invites[i]
		if inv.UsedAt == nil || inv.UsedByPeerID != peerID || inv.RevokedAt != nil {
			continue
		}
		inv.RevokedAt = &now
		if err := s.invites.Update(ctx, inv); err != nil {
			return count, err
		}
		count++
	}
	if count == 0 {
		return 0, nil
	}
	_, err = s.Supervise(ctx)
	return count, err
}

// IsPeerRevoked reports whether a device has claimed pairings but no remaining
// active pairing. It is used to reject requests arriving over the Iroh proxy
// after an administrator revokes device access.
func (s *Service) IsPeerRevoked(ctx context.Context, peerID string) (bool, error) {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return false, nil
	}
	if s.pairings != nil {
		pairing, err := s.pairings.GetByPeerID(ctx, peerID)
		if err != nil {
			return false, err
		}
		return pairing != nil && pairing.RevokedAt != nil, nil
	}
	invites, err := s.invites.List(ctx)
	if err != nil {
		return false, err
	}
	hasRevoked := false
	for _, inv := range invites {
		if inv.UsedAt == nil || inv.UsedByPeerID != peerID {
			continue
		}
		if inv.RevokedAt == nil {
			return false, nil
		}
		hasRevoked = true
	}
	return hasRevoked, nil
}

// IsPeerAuthorized reports whether a device has at least one consumed,
// non-revoked pairing. Expiry only limits the initial claim; a consumed pairing
// remains valid until an administrator explicitly revokes it.
func (s *Service) IsPeerAuthorized(ctx context.Context, peerID string) (bool, error) {
	return s.AuthorizePeer(ctx, peerID, "")
}

// AuthorizePeer verifies the durable device pairing. Legacy rows created by the schema
// migration have no credential hash and temporarily retain peer-ID authorization until the
// updated client rotates them through UpgradePairingCredential.
func (s *Service) AuthorizePeer(ctx context.Context, peerID, credential string) (bool, error) {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return false, nil
	}
	if s.pairings != nil {
		pairing, err := s.pairings.GetByPeerID(ctx, peerID)
		if err != nil {
			return false, err
		}
		if pairing == nil || pairing.RevokedAt != nil {
			return false, nil
		}
		if pairing.CredentialHash != "" {
			actual, err := hashPairingCredential(credential)
			if err != nil {
				return false, nil
			}
			if subtle.ConstantTimeCompare([]byte(pairing.CredentialHash), []byte(actual)) != 1 {
				return false, nil
			}
		}
		s.touchPairing(ctx, pairing)
		return true, nil
	}
	invites, err := s.invites.List(ctx)
	if err != nil {
		return false, err
	}
	for _, inv := range invites {
		if inv.UsedAt != nil && inv.RevokedAt == nil && inv.UsedByPeerID == peerID {
			return true, nil
		}
	}
	return false, nil
}

// (Supervise rewrites the rendezvous file, so RevokeInvite relies on it via the call above.)

func (s *Service) ClaimInvite(ctx context.Context, token, peerID string, credentials ...string) (models.RemoteAccessInvite, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return models.RemoteAccessInvite{}, ErrInvalidToken
	}
	peerID = strings.TrimSpace(peerID)
	if peerID == "" || len(peerID) > 256 {
		return models.RemoteAccessInvite{}, ErrInvalidPeerID
	}
	credential := ""
	if len(credentials) > 0 {
		credential = strings.TrimSpace(credentials[0])
	}
	credentialHash := ""
	if credential != "" {
		var err error
		credentialHash, err = hashPairingCredential(credential)
		if err != nil {
			return models.RemoteAccessInvite{}, err
		}
		// A staged client can safely retry after the first claim response was lost and
		// the invitation secret was already retired.
		if s.pairings != nil {
			pairing, err := s.pairings.GetByPeerID(ctx, peerID)
			if err != nil {
				return models.RemoteAccessInvite{}, err
			}
			if pairing != nil && pairing.RevokedAt == nil && pairing.CredentialHash != "" &&
				subtle.ConstantTimeCompare([]byte(pairing.CredentialHash), []byte(credentialHash)) == 1 {
				return s.latestClaimedInviteForPeer(ctx, peerID)
			}
		}
	}
	if s.pairings != nil && credentialHash == "" {
		return models.RemoteAccessInvite{}, ErrInvalidPairingCredential
	}
	tokenHash := HashInviteToken(token)
	now := s.now()
	var inv *models.RemoteAccessInvite
	var err error
	claimedAtomically := false
	if claimer, ok := s.pairings.(datastore.RemoteAccessPairingClaimer); ok {
		inv, err = claimer.ClaimInvite(ctx, tokenHash, peerID, credentialHash, uuid.NewString(), now)
		claimedAtomically = true
	} else {
		inv, err = s.invites.ClaimByTokenHash(ctx, tokenHash, peerID, now)
	}
	if err != nil {
		return models.RemoteAccessInvite{}, err
	}
	if inv == nil {
		existing, err := s.invites.GetByTokenHash(ctx, tokenHash)
		if err != nil {
			return models.RemoteAccessInvite{}, err
		}
		if existing == nil {
			return models.RemoteAccessInvite{}, ErrInviteNotFound
		}
		if existing.RevokedAt != nil {
			return models.RemoteAccessInvite{}, ErrInviteRevoked
		}
		if !now.Before(existing.ExpiresAt) {
			return models.RemoteAccessInvite{}, ErrInviteExpired
		}
		return models.RemoteAccessInvite{}, ErrInviteUsed
	}
	if s.pairings != nil && !claimedAtomically {
		pairing, err := s.pairings.GetByPeerID(ctx, peerID)
		if err != nil {
			return models.RemoteAccessInvite{}, err
		}
		if pairing == nil {
			pairing = &models.RemoteAccessPairing{
				ID: uuid.NewString(), PeerID: peerID, CreatedAt: now,
			}
		}
		inviteID := inv.ID
		pairing.InviteID = &inviteID
		pairing.CredentialHash = credentialHash
		pairing.PeerName = inv.PeerName
		pairing.CreatedBy = inv.CreatedBy
		pairing.RevokedAt = nil
		if pairing.CreatedAt.IsZero() {
			pairing.CreatedAt = now
		}
		if existing, err := s.pairings.Get(ctx, pairing.ID); err != nil {
			return models.RemoteAccessInvite{}, err
		} else if existing == nil {
			if err := s.pairings.Create(ctx, pairing); err != nil {
				return models.RemoteAccessInvite{}, err
			}
		} else if err := s.pairings.Update(ctx, pairing); err != nil {
			return models.RemoteAccessInvite{}, err
		}

		// The pairing is now the durable authorization. Retire both copies of the
		// invitation secret so backups and administrative APIs cannot disclose it.
		inv.ConnectionCode = ""
		inv.TokenHash = "claimed:" + inv.ID
		if err := s.invites.Update(ctx, inv); err != nil {
			return models.RemoteAccessInvite{}, err
		}
	}
	// The invite is now claimed, so its code no longer needs to be resolvable on the DHT;
	// drop it immediately rather than waiting for the next Supervise tick. Best-effort:
	// Supervise re-syncs on its timer, so a transient failure here self-heals.
	s.trySyncRendezvousCodes(ctx)
	inv.Token = ""
	return *inv, nil
}
