// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

//go:build wails

package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/bbmumford/mercury/discovery"
	"github.com/bbmumford/mercury/order"
	"github.com/bbmumford/mercury/profile"
	"github.com/bbmumford/mercury/reputation"
	meshruntime "github.com/bbmumford/mercury/runtime/mesh"
	"github.com/bbmumford/mercury/store"

	minerva_messaging "github.com/bbmumford/minerva/messaging"
)

// GetStore returns the current store root with all metadata.
func (a *App) GetStore() (*store.StoreRoot, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}
	root := a.sdk.Store.LastRoot()
	if root == nil {
		// No store published yet, publish one now to return fresh state.
		published, err := a.sdk.Store.Publish()
		if err != nil {
			return nil, fmt.Errorf("publish store: %w", err)
		}
		return published, nil
	}
	return root, nil
}

// AddListing adds a new listing to the local store and returns its ID.
func (a *App) AddListing(listing store.Listing) (string, error) {
	if a.sdk == nil {
		return "", fmt.Errorf("sdk not initialized")
	}
	if listing.ID == "" {
		listing.ID = generateListingID()
	}
	listing.StoreID = a.sdk.StoreID()
	listing.SellerID = hex.EncodeToString(a.sdk.PublicKey())
	listing.Active = true
	listing.CreatedAt = time.Now()
	listing.UpdatedAt = time.Now()

	if err := a.sdk.Store.AddListing(&listing); err != nil {
		return "", fmt.Errorf("add listing: %w", err)
	}

	// Index the listing for search.
	a.sdk.Search.Add(discovery.SearchEntry{
		ListingID:   listing.ID,
		Title:       listing.Title,
		Description: listing.Description,
		Category:    listing.Category,
		Price:       listing.Price,
		SellerID:    listing.SellerID,
		Keywords:    listing.Keywords,
		UpdatedAt:   listing.UpdatedAt,
	})

	// A digital good's content is pinned on paid replicators under the
	// listing's terms when the mesh runtime has an escrow factory; pinning
	// waits for replicators' offers, so it runs apart from the add.
	if a.mesh != nil && listing.Digital && listing.DigitalCID != "" {
		l := listing
		go func() {
			if _, err := a.mesh.PinListing(a.ctx, &l); err != nil && !errors.Is(err, meshruntime.ErrPinningOff) {
				log.Printf("mercury: pin listing %s: %v", l.ID, err)
			}
		}()
	}

	return listing.ID, nil
}

// RemoveListing removes a listing from the local store by ID.
func (a *App) RemoveListing(id string) error {
	if a.sdk == nil {
		return fmt.Errorf("sdk not initialized")
	}
	return a.sdk.Store.RemoveListing(id)
}

// AllListings returns all listings in the local store.
func (a *App) AllListings() ([]store.Listing, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}
	ptrs := a.sdk.Store.AllListings()
	listings := make([]store.Listing, len(ptrs))
	for i, p := range ptrs {
		listings[i] = *p
	}
	return listings, nil
}

// CreateOrder creates a new order from the given parameters. The buyer signs
// the order intent and it enters Pending state awaiting escrow funding.
func (a *App) CreateOrder(params OrderParams) (string, error) {
	if a.sdk == nil {
		return "", fmt.Errorf("sdk not initialized")
	}

	intentID := generateOrderID()
	intent := order.OrderIntent{
		ID:          intentID,
		BuyerPubKey: a.sdk.PublicKey(),
		ListingID:   params.ListingID,
		VariantID:   params.VariantID,
		Quantity:    params.Quantity,
		ChainID:     params.ChainID,
		Timestamp:   time.Now(),
	}

	// Sign the intent with our identity key.
	if err := order.SignOrderIntent(&intent, a.sdk.Commerce.IdentityKey); err != nil {
		return "", fmt.Errorf("sign order intent: %w", err)
	}

	created, err := a.sdk.Orders.CreateOrder(intent)
	if err != nil {
		return "", fmt.Errorf("create order: %w", err)
	}

	// Send a message to the seller if a message was provided.
	if params.Message != "" {
		_ = a.sendOrderMessage(created.Intent.SellerPubKey, intentID, params.Message)
	}

	return intentID, nil
}

// AcceptOrder transitions an order from Funded to Accepted (seller flow).
func (a *App) AcceptOrder(orderID string) error {
	if a.sdk == nil {
		return fmt.Errorf("sdk not initialized")
	}

	fc := order.FulfillmentCommitment{
		OrderID:      orderID,
		SellerPubKey: a.sdk.PublicKey(),
		EstDelivery:  time.Now().Add(7 * 24 * time.Hour),
		Timestamp:    time.Now(),
	}

	if err := order.SignFulfillment(&fc, a.sdk.Commerce.IdentityKey); err != nil {
		return fmt.Errorf("sign fulfillment: %w", err)
	}

	if _, err := a.sdk.Orders.AcceptOrder(orderID, fc); err != nil {
		return fmt.Errorf("accept order: %w", err)
	}

	return nil
}

// GetOrders returns all orders (both as buyer and seller).
func (a *App) GetOrders() ([]order.Order, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}
	ptrs := a.sdk.Orders.List()
	orders := make([]order.Order, len(ptrs))
	for i, p := range ptrs {
		orders[i] = *p
	}
	return orders, nil
}

// SendMessage sends an encrypted direct message to a peer via a
// Minerva 2-member Conversation. The Conversation's ChannelID is
// deterministic so both sides converge on the same channel handle.
func (a *App) SendMessage(to string, content string) error {
	if a.sdk == nil {
		return fmt.Errorf("sdk not initialized")
	}

	toBytes, err := hex.DecodeString(to)
	if err != nil {
		return fmt.Errorf("invalid recipient pubkey: %w", err)
	}
	if len(toBytes) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid recipient pubkey size %d", len(toBytes))
	}

	chanID := conversationChannelID(a.sdk.PublicKey(), ed25519.PublicKey(toBytes))
	peerID := minerva_messaging.PeerIDFromBytes(toBytes)
	conv, err := a.sdk.Messenger.OpenConversation(chanID, []minerva_messaging.PeerID{peerID})
	if err != nil {
		return fmt.Errorf("open conversation: %w", err)
	}

	if _, err := conv.Send(a.ctx, []byte(content)); err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	return nil
}

// GetMessages returns the decrypted message history for a 1:1 conversation
// with peerID (hex-encoded Ed25519 public key), sorted by SentAt ascending.
func (a *App) GetMessages(peerID string) ([]minerva_messaging.Message, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}
	peerBytes, err := hex.DecodeString(peerID)
	if err != nil {
		return nil, fmt.Errorf("invalid peer pubkey: %w", err)
	}
	if len(peerBytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid peer pubkey size %d", len(peerBytes))
	}
	chanID := conversationChannelID(a.sdk.PublicKey(), ed25519.PublicKey(peerBytes))
	conv := a.sdk.Messenger.Conversation(chanID)
	if conv == nil {
		return nil, nil
	}
	return decryptedHistory(conv), nil
}

// SearchListings performs a full-text search across the listing index.
func (a *App) SearchListings(query string) ([]discovery.SearchEntry, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}
	results := a.sdk.Search.Search(query, 50)
	return results, nil
}

// GetProfile returns the local user's profile.
func (a *App) GetProfile() (*profile.UserProfile, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}
	p, err := a.sdk.Profiles.Get(a.sdk.PublicKey())
	if err != nil {
		return nil, fmt.Errorf("get profile: %w", err)
	}
	return p, nil
}

// SetProfile updates the local user's profile and broadcasts it via gossip.
func (a *App) SetProfile(p profile.UserProfile) error {
	if a.sdk == nil {
		return fmt.Errorf("sdk not initialized")
	}

	p.PubKey = a.sdk.PublicKey()
	p.UpdatedAt = time.Now()
	if p.JoinedAt.IsZero() {
		p.JoinedAt = time.Now()
	}

	if err := p.Sign(a.sdk.Commerce.IdentityKey); err != nil {
		return fmt.Errorf("sign profile: %w", err)
	}

	return a.sdk.Profiles.Set(p)
}

// GetReputation returns the composite reputation summary for a seller.
func (a *App) GetReputation(pubkey string) (*reputation.SellerSummary, error) {
	if a.sdk == nil {
		return nil, fmt.Errorf("sdk not initialized")
	}

	pkBytes, err := hex.DecodeString(pubkey)
	if err != nil {
		return nil, fmt.Errorf("invalid pubkey: %w", err)
	}

	summary := a.sdk.Reputation.Summary(ed25519.PublicKey(pkBytes))
	return &summary, nil
}

// GetWalletAddress derives the wallet address for a given chain ID.
func (a *App) GetWalletAddress(chainID string) (string, error) {
	if a.sdk == nil {
		return "", fmt.Errorf("sdk not initialized")
	}
	return a.sdk.Commerce.ChainAddress(chainID)
}

// GetPeerCount returns the number of connected peers.
func (a *App) GetPeerCount() int {
	if a.sdk == nil {
		return 0
	}
	return a.sdk.Replication.PeerCount()
}

// sendOrderMessage is a helper that sends a message linked to an order.
// The order association is prepended to the body as a pseudo-header so it
// round-trips through the standard Conversation encryption path — the
// consumer side parses it back out when rendering.
func (a *App) sendOrderMessage(toPubKey ed25519.PublicKey, orderID string, content string) error {
	chanID := conversationChannelID(a.sdk.PublicKey(), toPubKey)
	peerID := minerva_messaging.PeerIDFromBytes(toPubKey)
	conv, err := a.sdk.Messenger.OpenConversation(chanID, []minerva_messaging.PeerID{peerID})
	if err != nil {
		return fmt.Errorf("open conversation: %w", err)
	}
	body := []byte(fmt.Sprintf("order:%s\n%s", orderID, content))
	if _, err := conv.Send(a.ctx, body); err != nil {
		return fmt.Errorf("send order message: %w", err)
	}
	return nil
}

// generateListingID creates a unique listing identifier.
func generateListingID() string {
	return fmt.Sprintf("lst_%s_%d", randomHex(8), time.Now().UnixNano())
}

// generateOrderID creates a unique order identifier.
func generateOrderID() string {
	return fmt.Sprintf("ord_%s_%d", randomHex(8), time.Now().UnixNano())
}

// generateMessageID creates a unique message identifier.
func generateMessageID() string {
	return fmt.Sprintf("msg_%s_%d", randomHex(8), time.Now().UnixNano())
}
