/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	pb "github.com/bbmumford/mercury/store/proto"
	"github.com/bbmumford/plutus/observability"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/protobuf/proto"
)

const (
	// TopicStoreDirectory is the gossip topic for store advertisements.
	TopicStoreDirectory = "mercury.stores.directory"
	// TopicStoreReplicate is the gossip topic for replicator pin announcements.
	TopicStoreReplicate = "mercury.stores.replicate"

	// StreamIDStoreListing is the Aether stream ID for listing data requests.
	StreamIDStoreListing uint64 = 200
	// StreamIDStoreMedia is the Aether stream ID for media blob requests.
	StreamIDStoreMedia uint64 = 201
)

var (
	ErrAlreadyPinned   = errors.New("replication: store already pinned")
	ErrNotPinned       = errors.New("replication: store not pinned")
	ErrStaleVersion    = errors.New("replication: refusing stale store version")
	ErrCapacityExhaust = errors.New("replication: storage capacity exhausted")
)

// PinAnnouncement is broadcast by replicators to advertise that they are
// serving a store's data.
type PinAnnouncement struct {
	ReplicatorPubKey ed25519.PublicKey
	StoreID          string
	StoreVersion     uint64
	CapacityMB       uint64
	Signature        []byte
}

// SignPinAnnouncement signs a PinAnnouncement with the replicator's private key.
func SignPinAnnouncement(pa *PinAnnouncement, privKey ed25519.PrivateKey) error {
	if privKey == nil {
		return ErrNilPrivateKey
	}
	payload := pinSigningPayload(pa)
	pa.Signature = ed25519.Sign(privKey, payload)
	return nil
}

// VerifyPinAnnouncement verifies the signature on a PinAnnouncement.
func VerifyPinAnnouncement(pa *PinAnnouncement) bool {
	if pa.ReplicatorPubKey == nil || pa.Signature == nil {
		return false
	}
	payload := pinSigningPayload(pa)
	return ed25519.Verify(pa.ReplicatorPubKey, payload, pa.Signature)
}

func pinSigningPayload(pa *PinAnnouncement) []byte {
	msg := &pb.PinAnnouncementProto{
		ReplicatorPubKey: pa.ReplicatorPubKey,
		StoreId:          pa.StoreID,
		StoreVersion:     pa.StoreVersion,
		CapacityMb:       pa.CapacityMB,
	}
	data, _ := proto.Marshal(msg)
	return data
}

// StoreAd is broadcast by sellers to advertise their store on the directory topic.
type StoreAd struct {
	OwnerPubKey  ed25519.PublicKey
	Name         string
	Categories   []string
	Version      uint64
	ListingCount uint64
	MerkleRoot   []byte
	Addresses    []string // custom announce addresses for reaching this node
	Signature    []byte
}

// SignStoreAd signs a StoreAd with the owner's private key.
func SignStoreAd(ad *StoreAd, privKey ed25519.PrivateKey) error {
	if privKey == nil {
		return ErrNilPrivateKey
	}
	payload := adSigningPayload(ad)
	ad.Signature = ed25519.Sign(privKey, payload)
	return nil
}

// VerifyStoreAd verifies the signature on a StoreAd.
func VerifyStoreAd(ad *StoreAd) bool {
	if ad.OwnerPubKey == nil || ad.Signature == nil {
		return false
	}
	payload := adSigningPayload(ad)
	return ed25519.Verify(ad.OwnerPubKey, payload, ad.Signature)
}

func adSigningPayload(ad *StoreAd) []byte {
	msg := &pb.StoreAdProto{
		OwnerPubKey:  ad.OwnerPubKey,
		Name:         ad.Name,
		Categories:   ad.Categories,
		Version:      ad.Version,
		ListingCount: ad.ListingCount,
		MerkleRoot:   ad.MerkleRoot,
	}
	data, _ := proto.Marshal(msg)
	return data
}

// pinnedStore holds local state for a pinned (replicated) store.
type pinnedStore struct {
	root     *StoreRoot
	listings []*Listing
	pinnedAt time.Time
}

// ReplicationManager handles gossip-based store advertisement and replication.
// Sellers call Advertise to broadcast their store root. Replicators call
// Replicate to pin a remote store. ServeStore handles incoming data requests.
type ReplicationManager struct {
	mu    sync.RWMutex
	store *StoreManager
	node  swarmtopic.Node
	subs  swarmtopic.Subscriptions
	peers map[string]time.Time // replicator peerID -> last sync

	// pinned holds stores that this node is replicating for others.
	pinned map[string]*pinnedStore

	// replicatorPubKey is this node's identity when acting as a replicator.
	replicatorPubKey ed25519.PublicKey
	replicatorPriv   ed25519.PrivateKey

	// capacityMB is the storage budget for pinned stores.
	capacityMB uint64

	// adSubscribers receives StoreAd broadcasts from the directory topic.
	adSubscribers []func(StoreAd)

	// pinSubscribers receives PinAnnouncement broadcasts.
	pinSubscribers []func(PinAnnouncement)

	// announceAddresses are custom reachability addresses to include in StoreAds.
	announceAddresses []string
}

// NewReplicationManager creates a ReplicationManager wired to the given
// StoreManager (for the local store) and the host's swarm node (for gossip).
func NewReplicationManager(store *StoreManager, node swarmtopic.Node) *ReplicationManager {
	rm := &ReplicationManager{
		store:  store,
		node:   node,
		peers:  make(map[string]time.Time),
		pinned: make(map[string]*pinnedStore),
	}
	return rm
}

// SetReplicatorIdentity configures the keypair used when this node acts as
// a replicator (pins and serves other stores).
func (r *ReplicationManager) SetReplicatorIdentity(pub ed25519.PublicKey, priv ed25519.PrivateKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replicatorPubKey = pub
	r.replicatorPriv = priv
}

// SetAnnounceAddresses sets the custom reachability addresses that will be
// included in StoreAd broadcasts so peers know WHERE to fetch this store.
func (r *ReplicationManager) SetAnnounceAddresses(addrs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.announceAddresses = addrs
}

// SetCapacity sets the maximum storage budget (in MB) for pinned stores.
func (r *ReplicationManager) SetCapacity(mb uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capacityMB = mb
}

// OnStoreAd registers a callback for incoming StoreAd broadcasts.
func (r *ReplicationManager) OnStoreAd(fn func(StoreAd)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adSubscribers = append(r.adSubscribers, fn)
}

// OnPinAnnouncement registers a callback for incoming pin announcements.
func (r *ReplicationManager) OnPinAnnouncement(fn func(PinAnnouncement)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pinSubscribers = append(r.pinSubscribers, fn)
}

// RegisterTopics subscribes to the directory and replicate topics.
// Must be called before Advertise or StartListening.
func (r *ReplicationManager) RegisterTopics() error {
	if err := r.subs.Subscribe(r.node, TopicStoreDirectory, &adSubscriber{rm: r}); err != nil {
		return fmt.Errorf("replication: subscribe to the directory topic: %w", err)
	}
	if err := r.subs.Subscribe(r.node, TopicStoreReplicate, &pinSubscriber{rm: r}); err != nil {
		r.subs.Close()
		return fmt.Errorf("replication: subscribe to the replicate topic: %w", err)
	}

	return nil
}

// Close releases the topics RegisterTopics subscribed on the host's node,
// which outlives the manager: after Close no store ad or pin announcement
// reaches it from the node. It is safe to call more than once.
func (r *ReplicationManager) Close() {
	r.subs.Close()
}

// Advertise publishes the current store root as a StoreAd via the directory
// gossip topic. Calls Publish() on the StoreManager to get a fresh root.
func (r *ReplicationManager) Advertise(ctx context.Context) error {
	root, err := r.store.Publish()
	if err != nil {
		return fmt.Errorf("replication: publish store: %w", err)
	}

	priv := r.store.PrivKey()

	r.mu.RLock()
	addrs := r.announceAddresses
	r.mu.RUnlock()

	ad := &StoreAd{
		OwnerPubKey:  root.OwnerPubKey,
		Name:         root.Name,
		Categories:   root.Categories,
		Version:      root.Version,
		ListingCount: uint64(r.store.ListingCount()),
		MerkleRoot:   root.MerkleRoot,
		Addresses:    addrs,
	}

	if err := SignStoreAd(ad, priv); err != nil {
		return fmt.Errorf("replication: sign ad: %w", err)
	}

	data, err := marshalStoreAd(ad)
	if err != nil {
		return fmt.Errorf("replication: marshal ad: %w", err)
	}

	if err := swarmtopic.Broadcast(r.node, TopicStoreDirectory, data); err != nil {
		return fmt.Errorf("replication: broadcast ad: %w", err)
	}

	return nil
}

// unpin takes back a pin Replicate made when its announcement could not be
// signed, encoded or published: a pin peers never heard of is not held, so the
// caller can replicate the same root again (a held pin of that version would
// answer ErrStaleVersion). The pin a newer call has since replaced is left
// alone. Callers hold r.mu.
func (r *ReplicationManager) unpin(storeID string, pin, prev *pinnedStore, hadPrev bool) {
	if r.pinned[storeID] != pin {
		return
	}
	if hadPrev {
		r.pinned[storeID] = prev
	} else {
		delete(r.pinned, storeID)
	}
}

// Replicate pins a remote store by fetching its data and storing it locally.
// The storeRoot must have a valid signature. If a newer version is already
// pinned, ErrStaleVersion is returned. With a replicator identity set, the pin
// is announced on TopicStoreReplicate; when the announcement cannot be signed,
// encoded or published, the pin is taken back and the error returned.
func (r *ReplicationManager) Replicate(ctx context.Context, storeRoot StoreRoot) error {
	ctx, span := observability.Tracer("mercury.store").Start(ctx, "ReplicationManager.Replicate")
	defer span.End()
	// Verify the store root signature.
	if err := VerifyStoreRoot(&storeRoot); err != nil {
		wrapped := fmt.Errorf("replication: verify store root: %w", err)
		observability.RecordError(span, wrapped)
		return wrapped
	}

	storeID := StoreID(storeRoot.OwnerPubKey)

	// Prepare the pin announcement payload before acquiring the lock so we
	// can publish outside the lock (Publish notifies local subscribers which
	// acquire RLock, causing a deadlock if we hold the write lock).
	var pinData []byte

	r.mu.Lock()

	// Check version monotonicity.
	if existing, ok := r.pinned[storeID]; ok {
		if storeRoot.Version <= existing.root.Version {
			r.mu.Unlock()
			return ErrStaleVersion
		}
	}

	// Pin the store root (listings will be populated by ServeStore or delta sync).
	prev, hadPrev := r.pinned[storeID]
	pin := &pinnedStore{
		root:     &storeRoot,
		listings: nil,
		pinnedAt: time.Now(),
	}
	r.pinned[storeID] = pin

	// Build pin announcement while holding the lock.
	var announceErr error
	if r.replicatorPubKey != nil && r.replicatorPriv != nil {
		pa := &PinAnnouncement{
			ReplicatorPubKey: r.replicatorPubKey,
			StoreID:          storeID,
			StoreVersion:     storeRoot.Version,
			CapacityMB:       r.capacityMB,
		}
		if announceErr = SignPinAnnouncement(pa, r.replicatorPriv); announceErr == nil {
			pinData, announceErr = marshalPinAnnouncement(pa)
		}
	}
	if announceErr != nil {
		r.unpin(storeID, pin, prev, hadPrev)
	}

	r.mu.Unlock()

	// Publish outside the lock to avoid deadlock with subscriber callbacks.
	if announceErr == nil && pinData != nil {
		if announceErr = swarmtopic.Broadcast(r.node, TopicStoreReplicate, pinData); announceErr != nil {
			r.mu.Lock()
			r.unpin(storeID, pin, prev, hadPrev)
			r.mu.Unlock()
		}
	}
	if announceErr != nil {
		wrapped := fmt.Errorf("replication: announce pin of store %s: %w", storeID, announceErr)
		observability.RecordError(span, wrapped)
		return wrapped
	}

	span.SetAttributes(attribute.String("mercury.store.id", storeID))
	observability.StoreReplicateCount().Add(ctx, 1)
	return nil
}

// Unpin removes a pinned store from local storage.
func (r *ReplicationManager) Unpin(storeID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.pinned[storeID]; !ok {
		return ErrNotPinned
	}
	delete(r.pinned, storeID)
	return nil
}

// IsPinned returns true if the given store is currently pinned.
func (r *ReplicationManager) IsPinned(storeID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.pinned[storeID]
	return ok
}

// PinnedVersion returns the version of a pinned store, or 0 if not pinned.
func (r *ReplicationManager) PinnedVersion(storeID string) uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if ps, ok := r.pinned[storeID]; ok {
		return ps.root.Version
	}
	return 0
}

// PinnedStoreIDs returns the IDs of all pinned stores.
func (r *ReplicationManager) PinnedStoreIDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.pinned))
	for id := range r.pinned {
		ids = append(ids, id)
	}
	return ids
}

// SetPinnedListings sets the listing data for a pinned store (e.g., after
// fetching via Aether BULK).
func (r *ReplicationManager) SetPinnedListings(storeID string, listings []*Listing) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ps, ok := r.pinned[storeID]
	if !ok {
		return ErrNotPinned
	}
	ps.listings = listings
	return nil
}
