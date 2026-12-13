/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package profile

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
)

const (
	// topicProfiles is the StatefulMerge topic for user profiles.
	topicProfiles = "mercury.profiles"

	// maxBioLength is the maximum bio length in characters.
	maxBioLength = 500

	// maxNameLength is the maximum display name length.
	maxNameLength = 64
)

// UserProfile represents a user's public identity on the Mercury marketplace.
// Profiles are published into their author key's slot on the swarm node and
// stored locally.
type UserProfile struct {
	PubKey    ed25519.PublicKey `json:"pubKey"`
	Name      string            `json:"name"`
	Bio       string            `json:"bio"`
	AvatarCID string            `json:"avatarCid"` // content-addressed avatar image
	Location  string            `json:"location"`  // general area, not exact (ISO 3166-1 alpha-2)
	JoinedAt  time.Time         `json:"joinedAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
	Signature []byte            `json:"signature"`
}

// profileDigest computes the SHA-256 hash of all UserProfile fields except Signature.
func profileDigest(p *UserProfile) []byte {
	h := sha256.New()
	h.Write(p.PubKey)
	h.Write([]byte(p.Name))
	h.Write([]byte(p.Bio))
	h.Write([]byte(p.AvatarCID))
	h.Write([]byte(p.Location))
	h.Write([]byte(p.JoinedAt.Format(time.RFC3339Nano)))
	h.Write([]byte(p.UpdatedAt.Format(time.RFC3339Nano)))
	return h.Sum(nil)
}

// Sign signs the profile with the owner's Ed25519 private key.
func (p *UserProfile) Sign(privateKey ed25519.PrivateKey) error {
	if len(privateKey) != ed25519.PrivateKeySize {
		return fmt.Errorf("profile: invalid private key size %d", len(privateKey))
	}
	digest := profileDigest(p)
	p.Signature = ed25519.Sign(privateKey, digest)
	return nil
}

// Verify checks that the profile signature is valid.
func (p *UserProfile) Verify() bool {
	if len(p.PubKey) != ed25519.PublicKeySize {
		return false
	}
	if len(p.Signature) != ed25519.SignatureSize {
		return false
	}
	digest := profileDigest(p)
	return ed25519.Verify(p.PubKey, digest, p.Signature)
}

// ProfileService manages user profiles with gossip-based replication.
type ProfileService struct {
	node      swarmtopic.Node
	subs      swarmtopic.Subscriptions
	cache     map[string]*UserProfile // hex(pubkey) -> profile
	following map[string]bool         // hex(pubkey) -> true if following
	mu        sync.RWMutex
}

// NewProfileService creates a ProfileService on the host's swarm node. Each
// profile is published into its author key's slot on mercury.profiles, so a
// node subscribing later is replayed every current profile. A nil node keeps
// the service local.
func NewProfileService(node swarmtopic.Node) *ProfileService {
	ps := &ProfileService{
		node:      node,
		cache:     make(map[string]*UserProfile),
		following: make(map[string]bool),
	}

	// Subscribe for peers' profiles (replayed, then live).
	// A fresh Subscriptions is open, so the only refusal is the node's own,
	// and a service that hears nothing still works locally.
	_ = ps.subs.Subscribe(node, topicProfiles, &profileSubscriber{service: ps})

	return ps
}

// Close releases the service's subscription on the host's node, which
// outlives the service: after Close no profile reaches it from the node. It
// is safe to call more than once.
func (ps *ProfileService) Close() {
	ps.subs.Close()
}

// Set publishes a user profile. The profile must be signed and valid.
func (ps *ProfileService) Set(profile UserProfile) error {
	// Apply locally, under the rule a peer's copy is admitted by.
	if err := ps.mergeProfile(&profile); err != nil {
		return err
	}

	// Publish to gossip — mergeProfile already applied local state above.
	data, err := json.Marshal(profile)
	if err != nil {
		return fmt.Errorf("profile: marshal: %w", err)
	}

	// Publish into the author key's slot for peers.
	if err := swarmtopic.Publish(ps.node, topicProfiles, hex.EncodeToString(profile.PubKey), data); err != nil && !errors.Is(err, swarmtopic.ErrNoNode) {
		return fmt.Errorf("profile: publish: %w", err)
	}

	return nil
}

// Get retrieves a user profile by public key. Returns nil if not found.
func (ps *ProfileService) Get(pubkey ed25519.PublicKey) (*UserProfile, error) {
	if len(pubkey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("profile: invalid public key size %d", len(pubkey))
	}

	key := hex.EncodeToString(pubkey)

	ps.mu.RLock()
	defer ps.mu.RUnlock()

	p, ok := ps.cache[key]
	if !ok {
		return nil, nil
	}
	cp := *p
	return &cp, nil
}

// Follow adds a pubkey to the local following list.
func (ps *ProfileService) Follow(pubkey ed25519.PublicKey) error {
	if len(pubkey) != ed25519.PublicKeySize {
		return fmt.Errorf("profile: invalid public key size %d", len(pubkey))
	}

	key := hex.EncodeToString(pubkey)

	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.following[key] = true
	return nil
}

// Unfollow removes a pubkey from the local following list.
func (ps *ProfileService) Unfollow(pubkey ed25519.PublicKey) error {
	if len(pubkey) != ed25519.PublicKeySize {
		return fmt.Errorf("profile: invalid public key size %d", len(pubkey))
	}

	key := hex.EncodeToString(pubkey)

	ps.mu.Lock()
	defer ps.mu.Unlock()
	delete(ps.following, key)
	return nil
}

// Following returns a list of all pubkeys the user is following.
func (ps *ProfileService) Following() []ed25519.PublicKey {
	ps.mu.RLock()
	defer ps.mu.RUnlock()

	result := make([]ed25519.PublicKey, 0, len(ps.following))
	for hexKey := range ps.following {
		pub, err := hex.DecodeString(hexKey)
		if err != nil {
			continue
		}
		result = append(result, ed25519.PublicKey(pub))
	}
	return result
}

// IsFollowing returns true if the given pubkey is in the following list.
func (ps *ProfileService) IsFollowing(pubkey ed25519.PublicKey) bool {
	key := hex.EncodeToString(pubkey)

	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.following[key]
}

// CachedProfiles returns the count of locally cached profiles.
func (ps *ProfileService) CachedProfiles() int {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return len(ps.cache)
}

// mergeProfile admits one profile, from Set or from gossip
// (profileSubscriber.OnBroadcast, which also hands it every profile the node
// replays or repairs), under one rule, so a peer cannot place on one path a
// profile another refuses: validateProfile's checks, then the later
// UpdatedAt of the same author wins. Two versions with the same UpdatedAt
// are settled by the greater signature, so every node keeps the same one
// whatever order they arrived in. A profile no newer than the one held is not
// an error.
func (ps *ProfileService) mergeProfile(p *UserProfile) error {
	if err := validateProfile(p); err != nil {
		return err
	}
	key := hex.EncodeToString(p.PubKey)

	ps.mu.Lock()
	defer ps.mu.Unlock()

	if existing, ok := ps.cache[key]; ok && !profileSupersedes(p, existing) {
		return nil
	}
	cp := *p
	ps.cache[key] = &cp
	return nil
}

// profileSupersedes reports whether incoming replaces held: a later
// UpdatedAt, or the same UpdatedAt and a greater signature.
func profileSupersedes(incoming, held *UserProfile) bool {
	if !incoming.UpdatedAt.Equal(held.UpdatedAt) {
		return incoming.UpdatedAt.After(held.UpdatedAt)
	}
	return bytes.Compare(incoming.Signature, held.Signature) > 0
}

// validateProfile performs comprehensive validation on a profile.
func validateProfile(p *UserProfile) error {
	if len(p.PubKey) != ed25519.PublicKeySize {
		return fmt.Errorf("profile: invalid public key size %d", len(p.PubKey))
	}
	if p.Name == "" {
		return fmt.Errorf("profile: name is required")
	}
	if len(p.Name) > maxNameLength {
		return fmt.Errorf("profile: name length %d exceeds limit %d", len(p.Name), maxNameLength)
	}
	if len(p.Bio) > maxBioLength {
		return fmt.Errorf("profile: bio length %d exceeds limit %d", len(p.Bio), maxBioLength)
	}
	if p.JoinedAt.IsZero() {
		return fmt.Errorf("profile: joined_at is required")
	}
	if p.UpdatedAt.IsZero() {
		return fmt.Errorf("profile: updated_at is required")
	}
	if !p.Verify() {
		return fmt.Errorf("profile: invalid signature")
	}
	return nil
}

// profileSubscriber implements swarmtopic.Receiver for profile gossip.
type profileSubscriber struct {
	service *ProfileService
}

// OnBroadcast implements swarmtopic.Receiver. A refused profile is dropped:
// gossip is best-effort.
func (s *profileSubscriber) OnBroadcast(topic string, from string, payload []byte) {
	var p UserProfile
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	_ = s.service.mergeProfile(&p)
}
