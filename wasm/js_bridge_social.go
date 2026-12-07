//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/profile"
	"github.com/bbmumford/mercury/reputation"
)

// --- Messaging ---

// sendMessage sends a message to a recipient via a Minerva 1:1
// Conversation. Encryption + signing is handled by the Conversation
// (sender-key or double-ratchet depending on peer capability); the
// JS surface stays the same.
// Mercury.sendMessage(recipientID, content)
func (b *jsBridge) sendMessage(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("sendMessage: requires recipientID and content")
		}

		recipientHex := args[0].String()
		content := args[1].String()

		recipientPubKey, err := hex.DecodeString(recipientHex)
		if err != nil {
			return nil, fmt.Errorf("sendMessage: invalid recipient hex: %w", err)
		}
		if len(recipientPubKey) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("sendMessage: invalid recipient pubkey size %d", len(recipientPubKey))
		}

		senderPub := b.identityPub

		conv, err := b.openOrAttachConversation(ed25519.PublicKey(recipientPubKey))
		if err != nil {
			return nil, fmt.Errorf("sendMessage: open conversation: %w", err)
		}

		msg, err := conv.Send(context.Background(), []byte(content))
		if err != nil {
			return nil, fmt.Errorf("sendMessage: %w", err)
		}

		return map[string]interface{}{
			"id":        string(msg.ID),
			"from":      hex.EncodeToString(senderPub),
			"to":        recipientHex,
			"text":      content,
			"timestamp": msg.SentAt.Format(time.RFC3339),
			"time":      msg.SentAt.Format("15:04"),
		}, nil
	})
}

// getMessages returns messages for a peer (conversation history, decrypted).
// Mercury.getMessages(peerID) -> messages
func (b *jsBridge) getMessages(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getMessages: requires peerID")
		}

		peerID := args[0].String()
		peerBytes, err := hex.DecodeString(peerID)
		if err != nil {
			return nil, fmt.Errorf("getMessages: invalid peer hex: %w", err)
		}
		if len(peerBytes) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("getMessages: invalid peer pubkey size %d", len(peerBytes))
		}

		conv, err := b.openOrAttachConversation(ed25519.PublicKey(peerBytes))
		if err != nil {
			return nil, fmt.Errorf("getMessages: %w", err)
		}
		msgs := conv.History(time.Time{})

		data, err := json.Marshal(b.marshalConvMessages(conv, msgs))
		if err != nil {
			return nil, fmt.Errorf("getMessages: marshal: %w", err)
		}

		return string(data), nil
	})
}

// --- Discovery ---

// searchListings performs a full-text search across indexed listings.
// Mercury.searchListings(query, limit) -> results
func (b *jsBridge) searchListings(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("searchListings: requires query")
		}

		query := args[0].String()
		limit := 50
		if len(args) > 1 && !args[1].IsUndefined() && !args[1].IsNull() {
			limit = args[1].Int()
		}

		results := b.searchIdx.Search(query, limit)

		data, err := json.Marshal(results)
		if err != nil {
			return nil, fmt.Errorf("searchListings: marshal: %w", err)
		}

		return string(data), nil
	})
}

// browseCategory returns listings in a category.
// Mercury.browseCategory(category) -> listings
func (b *jsBridge) browseCategory(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("browseCategory: requires category")
		}

		category := args[0].String()

		// Try the search index first (has all indexed listings).
		results := b.searchIdx.ByCategory(category)
		if len(results) > 0 {
			data, err := json.Marshal(results)
			if err != nil {
				return nil, fmt.Errorf("browseCategory: marshal: %w", err)
			}
			return string(data), nil
		}

		// Fall back to category manager gossip cache.
		listings := b.catMgr.Browse(category)
		data, err := json.Marshal(listings)
		if err != nil {
			return nil, fmt.Errorf("browseCategory: marshal: %w", err)
		}

		return string(data), nil
	})
}

// --- Reputation ---

// getReputation returns the composite reputation score for a pubkey.
// Mercury.getReputation(pubkey) -> score
func (b *jsBridge) getReputation(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getReputation: requires pubkey")
		}

		pubkeyHex := args[0].String()
		pubkey, err := hex.DecodeString(pubkeyHex)
		if err != nil {
			return nil, fmt.Errorf("getReputation: invalid hex pubkey: %w", err)
		}

		score := b.mercuryRep.CompositeScore(ed25519.PublicKey(pubkey))
		summary := b.mercuryRep.Summary(ed25519.PublicKey(pubkey))

		data, err := json.Marshal(map[string]interface{}{
			"score":         score,
			"isNew":         summary.IsNew,
			"totalTrades":   summary.TotalTrades,
			"positiveRate":  summary.PositiveRate,
			"averageRating": summary.AverageRating,
			"reviewCount":   summary.ReviewCount,
		})
		if err != nil {
			return nil, fmt.Errorf("getReputation: marshal: %w", err)
		}

		return string(data), nil
	})
}

// submitReview submits a marketplace review for a seller.
// Mercury.submitReview(sellerPubKey, orderID, rating, title, body)
func (b *jsBridge) submitReview(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 5 {
			return nil, fmt.Errorf("submitReview: requires sellerPubKey, orderID, rating, title, body")
		}

		sellerHex := args[0].String()
		orderID := args[1].String()
		rating := args[2].Int()
		title := args[3].String()
		body := args[4].String()

		sellerPubKey, err := hex.DecodeString(sellerHex)
		if err != nil {
			return nil, fmt.Errorf("submitReview: invalid seller pubkey hex: %w", err)
		}

		// Use the bridge's persistent identity keypair.
		reviewerPub := b.identityPub
		reviewerPriv := b.identityPriv

		review := reputation.Review{
			ReviewerPubKey: reviewerPub,
			SellerPubKey:   ed25519.PublicKey(sellerPubKey),
			OrderID:        orderID,
			Rating:         rating,
			Title:          title,
			Body:           body,
			Timestamp:      time.Now(),
		}

		if err := review.Sign(reviewerPriv); err != nil {
			return nil, fmt.Errorf("submitReview: sign: %w", err)
		}

		if err := b.reviewSvc.Submit(review); err != nil {
			return nil, fmt.Errorf("submitReview: %w", err)
		}

		return nil, nil
	})
}

// --- Profile ---

// getProfile returns the user profile for a pubkey.
// Mercury.getProfile(pubkey) -> profile
func (b *jsBridge) getProfile(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getProfile: requires pubkey")
		}

		pubkeyHex := args[0].String()
		pubkey, err := hex.DecodeString(pubkeyHex)
		if err != nil {
			return nil, fmt.Errorf("getProfile: invalid hex pubkey: %w", err)
		}

		prof, err := b.profService.Get(ed25519.PublicKey(pubkey))
		if err != nil {
			return nil, fmt.Errorf("getProfile: %w", err)
		}
		if prof == nil {
			return nil, nil
		}

		data, err := json.Marshal(map[string]interface{}{
			"pubKey":    hex.EncodeToString(prof.PubKey),
			"name":      prof.Name,
			"bio":       prof.Bio,
			"avatarCid": prof.AvatarCID,
			"location":  prof.Location,
			"joinedAt":  prof.JoinedAt.Format(time.RFC3339),
			"updatedAt": prof.UpdatedAt.Format(time.RFC3339),
		})
		if err != nil {
			return nil, fmt.Errorf("getProfile: marshal: %w", err)
		}

		return string(data), nil
	})
}

// setProfile publishes a user profile.
// Mercury.setProfile(profile)
func (b *jsBridge) setProfile(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 || args[0].IsNull() || args[0].IsUndefined() {
			return nil, fmt.Errorf("setProfile: requires profile object")
		}

		p := args[0]

		// Always use the bridge's persistent identity keypair.
		pub := b.identityPub
		priv := b.identityPriv

		now := time.Now()
		prof := profile.UserProfile{
			PubKey:    pub,
			JoinedAt:  now,
			UpdatedAt: now,
		}

		if v := p.Get("name"); !v.IsUndefined() {
			prof.Name = v.String()
		}
		if v := p.Get("bio"); !v.IsUndefined() {
			prof.Bio = v.String()
		}
		if v := p.Get("avatarCid"); !v.IsUndefined() {
			prof.AvatarCID = v.String()
		}
		if v := p.Get("location"); !v.IsUndefined() {
			prof.Location = v.String()
		}

		if err := prof.Sign(priv); err != nil {
			return nil, fmt.Errorf("setProfile: sign: %w", err)
		}

		if err := b.profService.Set(prof); err != nil {
			return nil, fmt.Errorf("setProfile: %w", err)
		}

		return hex.EncodeToString(pub), nil
	})
}
