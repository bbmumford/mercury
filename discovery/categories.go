/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package discovery

import (
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/mercury/store"
	"github.com/bbmumford/swarm"
)

// topicPrefix is the gossip topic prefix for category channels.
const topicPrefix = "mercury.cat."

// maxCategoryDepth is the maximum hierarchy depth (dot-separated segments).
const maxCategoryDepth = 4

// announcementTTL is how long category announcements remain valid.
const announcementTTL = 24 * time.Hour

// CategoryChannel represents a subscribed category gossip channel.
type CategoryChannel struct {
	Name     string `json:"name"`
	TopicID  string `json:"topicId"`
	Listings int    `json:"listings"`
}

// CategoryAnnouncement is the lightweight payload published to category
// topics. It is signed by the store's owner: OwnerPubKey is the key StoreID
// names (store.StoreID), and Signature that key's signature over the
// announcement (announcementSigningBytes); a receiver stores only an
// announcement whose key names its StoreID and whose signature verifies.
type CategoryAnnouncement struct {
	StoreID     string `json:"s"`
	ListingID   string `json:"l"`
	Title       string `json:"t"`
	Price       uint64 `json:"p"`
	Currency    string `json:"c"`
	Category    string `json:"cat"`
	SellerID    string `json:"sel"`
	PublishedAt int64  `json:"ts"`
	OwnerPubKey []byte `json:"ownerPubKey"`
	Signature   []byte `json:"signature"`
}

// announcementDomain separates an announcement's signature from every other
// signature a store owner's key makes.
const announcementDomain = "mercury/category-announcement/v1"

var (
	// ErrNotTheStoreOwner is returned by PublishListing for a key whose
	// store.StoreID is not the listing's StoreID.
	ErrNotTheStoreOwner = errors.New("discovery: the key does not own the listing's store")
	// errAnnouncementUnsigned refuses an announcement without its owner's
	// key or signature.
	errAnnouncementUnsigned = errors.New("discovery: the announcement carries no owner signature")
	// errAnnouncementNotTheStore refuses an announcement whose key is not
	// the one its StoreID names.
	errAnnouncementNotTheStore = errors.New("discovery: the announcement's key does not name its store")
	// errAnnouncementForged refuses an announcement whose signature does not
	// verify under its owner's key.
	errAnnouncementForged = errors.New("discovery: the announcement's signature does not verify")
)

// announcementSigningBytes is what the store's owner signs: the domain and
// every field but the signature, each variable field length-prefixed so no
// two field sequences encode alike.
func announcementSigningBytes(a *CategoryAnnouncement) []byte {
	var b []byte
	put := func(v string) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		b = append(b, v...)
	}
	put(announcementDomain)
	put(a.StoreID)
	put(a.ListingID)
	put(a.Title)
	b = binary.BigEndian.AppendUint64(b, a.Price)
	put(a.Currency)
	put(a.Category)
	put(a.SellerID)
	b = binary.BigEndian.AppendUint64(b, uint64(a.PublishedAt))
	put(string(a.OwnerPubKey))
	return b
}

// verifyAnnouncement admits a only when its key is the one its StoreID names
// and its signature verifies under that key.
func verifyAnnouncement(a *CategoryAnnouncement) error {
	if len(a.OwnerPubKey) != ed25519.PublicKeySize || len(a.Signature) != ed25519.SignatureSize {
		return errAnnouncementUnsigned
	}
	if store.StoreID(ed25519.PublicKey(a.OwnerPubKey)) != a.StoreID {
		return errAnnouncementNotTheStore
	}
	if !ed25519.Verify(ed25519.PublicKey(a.OwnerPubKey), announcementSigningBytes(a), a.Signature) {
		return errAnnouncementForged
	}
	return nil
}

// CategoryManager manages category-scoped gossip channels for listing discovery.
// Each category maps to a swarm broadcast topic: mercury.cat.{category}.
type CategoryManager struct {
	node     swarmtopic.Node
	mu       sync.RWMutex
	closed   bool
	unsubs   map[string]swarm.Unsubscribe // category -> its subscription's release
	channels map[string]*CategoryChannel
	listings map[string]map[string]store.Listing // category -> listingID -> listing
	receiver *categoryReceiver
}

// categoryReceiver implements swarmtopic.Receiver to receive broadcast messages.
type categoryReceiver struct {
	mgr *CategoryManager
}

// OnBroadcast handles incoming category announcements from gossip. Only an
// announcement its store's owner signed, for the category whose topic it
// arrived on, is stored: the swarm record's signer is the node that sent it,
// which says nothing of whose store the listing is, and an announcement
// signed for one category must not be filed under another.
func (r *categoryReceiver) OnBroadcast(topic string, from string, payload []byte) {
	category := strings.TrimPrefix(topic, topicPrefix)

	var ann CategoryAnnouncement
	if err := json.Unmarshal(payload, &ann); err != nil {
		return
	}
	if ann.Category != category || verifyAnnouncement(&ann) != nil {
		return
	}

	// Check TTL
	if time.Since(time.Unix(ann.PublishedAt, 0)) > announcementTTL {
		return
	}

	r.mgr.mu.Lock()
	defer r.mgr.mu.Unlock()

	// Store the listing in all matching categories (exact + parent subscriptions)
	for cat, ch := range r.mgr.channels {
		if category == cat || strings.HasPrefix(category, cat+".") {
			listing := store.Listing{
				ID:        ann.ListingID,
				StoreID:   ann.StoreID,
				Title:     ann.Title,
				Price:     ann.Price,
				Currency:  ann.Currency,
				Category:  ann.Category,
				SellerID:  ann.SellerID,
				Active:    true,
				UpdatedAt: time.Unix(ann.PublishedAt, 0),
			}
			if r.mgr.listings[cat] == nil {
				r.mgr.listings[cat] = make(map[string]store.Listing)
			}
			r.mgr.listings[cat][ann.ListingID] = listing
			ch.Listings = len(r.mgr.listings[cat])
		}
	}
}

// NewCategoryManager creates a CategoryManager on the host's swarm node.
func NewCategoryManager(node swarmtopic.Node) *CategoryManager {
	cm := &CategoryManager{
		node:     node,
		unsubs:   make(map[string]swarm.Unsubscribe),
		channels: make(map[string]*CategoryChannel),
		listings: make(map[string]map[string]store.Listing),
	}
	cm.receiver = &categoryReceiver{mgr: cm}
	return cm
}

// Subscribe subscribes to a category gossip channel. The category must not
// exceed maxCategoryDepth levels. Subscribing to a parent category (e.g.
// "electronics") will also receive announcements for child categories
// (e.g. "electronics.phones").
func (cm *CategoryManager) Subscribe(category string) error {
	if err := validateCategory(category); err != nil {
		return err
	}

	topicName := topicPrefix + category

	cm.mu.Lock()
	defer cm.mu.Unlock()

	if cm.closed {
		return fmt.Errorf("discovery: the category manager is closed")
	}
	if _, exists := cm.channels[category]; exists {
		return nil // already subscribed
	}

	unsub, err := swarmtopic.Subscribe(cm.node, topicName, cm.receiver)
	if err != nil {
		return fmt.Errorf("discovery: subscribe to %q: %w", topicName, err)
	}
	cm.unsubs[category] = unsub

	cm.channels[category] = &CategoryChannel{
		Name:    category,
		TopicID: topicName,
	}
	cm.listings[category] = make(map[string]store.Listing)
	return nil
}

// Unsubscribe removes a category subscription. Listings cached for this
// category are discarded.
func (cm *CategoryManager) Unsubscribe(category string) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	if _, exists := cm.channels[category]; !exists {
		return fmt.Errorf("discovery: not subscribed to %q", category)
	}

	if unsub := cm.unsubs[category]; unsub != nil {
		unsub()
	}
	delete(cm.unsubs, category)
	delete(cm.channels, category)
	delete(cm.listings, category)
	return nil
}

// Close releases every category subscription on the host's node, which
// outlives the manager: after Close no listing reaches it from the node, and
// Subscribe is refused. It is safe to call more than once.
func (cm *CategoryManager) Close() {
	cm.mu.Lock()
	unsubs := cm.unsubs
	cm.unsubs = make(map[string]swarm.Unsubscribe)
	cm.closed = true
	cm.mu.Unlock()
	for _, unsub := range unsubs {
		unsub()
	}
}

// PublishListing publishes a listing to its category gossip channel, signed
// by owner, the private key of the listing's store (store.StoreID of its
// public key is the listing's StoreID); any other key is refused with
// ErrNotTheStoreOwner, since every receiver refuses an announcement its
// store's owner did not sign.
func (cm *CategoryManager) PublishListing(category string, listing store.Listing, owner ed25519.PrivateKey) error {
	if err := validateCategory(category); err != nil {
		return err
	}
	if len(owner) != ed25519.PrivateKeySize {
		return ErrNotTheStoreOwner
	}
	ownerPub := owner.Public().(ed25519.PublicKey)
	if store.StoreID(ownerPub) != listing.StoreID {
		return ErrNotTheStoreOwner
	}

	topicName := topicPrefix + category

	ann := CategoryAnnouncement{
		StoreID:     listing.StoreID,
		ListingID:   listing.ID,
		Title:       listing.Title,
		Price:       listing.Price,
		Currency:    listing.Currency,
		Category:    category,
		SellerID:    listing.SellerID,
		PublishedAt: time.Now().Unix(),
		OwnerPubKey: append([]byte(nil), ownerPub...),
	}
	ann.Signature = ed25519.Sign(owner, announcementSigningBytes(&ann))

	data, err := json.Marshal(ann)
	if err != nil {
		return fmt.Errorf("discovery: marshal announcement: %w", err)
	}

	if err := swarmtopic.Broadcast(cm.node, topicName, data); err != nil {
		return fmt.Errorf("discovery: publish to %q: %w", topicName, err)
	}
	return nil
}

// Browse returns all cached listings for a given category.
func (cm *CategoryManager) Browse(category string) []store.Listing {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	catListings, ok := cm.listings[category]
	if !ok {
		return nil
	}

	result := make([]store.Listing, 0, len(catListings))
	for _, l := range catListings {
		result = append(result, l)
	}
	return result
}

// Channels returns all currently subscribed category channels.
func (cm *CategoryManager) Channels() []*CategoryChannel {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	result := make([]*CategoryChannel, 0, len(cm.channels))
	for _, ch := range cm.channels {
		result = append(result, ch)
	}
	return result
}

// validateCategory checks category format: dot-separated, max depth 4,
// non-empty segments, lowercase alphanumeric.
func validateCategory(category string) error {
	if category == "" {
		return fmt.Errorf("discovery: empty category")
	}
	parts := strings.Split(category, ".")
	if len(parts) > maxCategoryDepth {
		return fmt.Errorf("discovery: category %q exceeds max depth %d", category, maxCategoryDepth)
	}
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("discovery: category %q has empty segment", category)
		}
		for _, c := range part {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
				return fmt.Errorf("discovery: category %q contains invalid character %q (must be lowercase alphanumeric)", category, string(c))
			}
		}
	}
	return nil
}

// DefaultCategories returns the fixed category taxonomy shipped with the client.
func DefaultCategories() []string {
	return []string{
		"electronics",
		"electronics.phones",
		"electronics.phones.iphone",
		"electronics.phones.android",
		"electronics.computers",
		"electronics.computers.laptops",
		"electronics.computers.desktops",
		"clothing",
		"clothing.mens",
		"clothing.womens",
		"home",
		"home.furniture",
		"home.appliances",
		"services",
		"services.digital",
		"services.local",
		"collectibles",
		"collectibles.art",
		"collectibles.coins",
	}
}
