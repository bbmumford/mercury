//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"strings"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/profile"

	minerva_messaging "github.com/bbmumford/minerva/messaging"
)

// --- Messaging extensions ---

// walkConversations iterates every Messenger-managed 1:1 Conversation
// that matches the mercury.dm.<a>:<b> prefix and invokes visit for each
// peer PeerID / Conversation / history tuple. The Messenger's internal
// map is not directly enumerable, so we re-derive candidate ChannelIDs
// from the peerActivity map (every peer we have ever exchanged a message
// with shows up there). This is a deliberate trade-off: conversations
// with peers we have never heard from do not appear until after the first
// inbound message, at which point their ChannelID is discovered.
func (b *jsBridge) walkConversations(visit func(peerHex string, conv *minerva_messaging.Conversation, history []minerva_messaging.Message)) {
	meHex := b.pubHex()
	b.mu.RLock()
	peers := make([]string, 0, len(b.peerActivity))
	for peer := range b.peerActivity {
		if peer == meHex {
			continue
		}
		peers = append(peers, peer)
	}
	b.mu.RUnlock()
	for _, peerHex := range peers {
		peerBytes, err := hex.DecodeString(peerHex)
		if err != nil || len(peerBytes) != ed25519.PublicKeySize {
			continue
		}
		chanID := conversationChannelID(b.identityPub, ed25519.PublicKey(peerBytes))
		conv := b.messenger.Conversation(chanID)
		if conv == nil {
			continue
		}
		visit(peerHex, conv, conv.History(time.Time{}))
	}
}

// getConversations returns one entry per peer with the last message summary.
// Mercury.getConversations() -> Promise<[{peerId, peerName, lastMessage, lastTime, unread}]>
func (b *jsBridge) getConversations(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		out := []map[string]interface{}{}
		b.walkConversations(func(peerHex string, conv *minerva_messaging.Conversation, history []minerva_messaging.Message) {
			if len(history) == 0 {
				return
			}
			last := history[len(history)-1]
			plaintext := messageText(conv, last)
			out = append(out, map[string]interface{}{
				"peerId":      peerHex,
				"peerName":    shortHex(peerHex),
				"lastMessage": plaintext,
				"lastTime":    last.SentAt.Format("15:04"),
				"unread":      0,
			})
		})
		return out, nil
	})
}

// getConversation returns the full message history with a peer, plaintext-
// decrypted where possible. Incoming messages run through the
// Conversation's sender-key / double-ratchet path; our own outgoing
// messages are sourced from the plaintext cache populated by sendMessage.
// Mercury.getConversation(peerId) -> Promise<{peerId, peerName, messages:[]}>
func (b *jsBridge) getConversation(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getConversation: requires peerId")
		}
		peerHex := args[0].String()
		peerBytes, err := hex.DecodeString(peerHex)
		if err != nil {
			return nil, fmt.Errorf("getConversation: invalid peer hex: %w", err)
		}
		if len(peerBytes) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("getConversation: invalid peer pubkey size %d", len(peerBytes))
		}

		conv, err := b.openOrAttachConversation(ed25519.PublicKey(peerBytes))
		if err != nil {
			return nil, fmt.Errorf("getConversation: %w", err)
		}
		history := conv.History(time.Time{})
		meHex := b.pubHex()
		msgs := []map[string]interface{}{}
		for _, m := range history {
			side := "them"
			if string(m.Author) == meHex {
				side = "me"
			}
			plaintext := messageText(conv, m)
			msgs = append(msgs, map[string]interface{}{
				"id":   string(m.ID),
				"from": side,
				"text": plaintext,
				"time": m.SentAt.Format("15:04"),
			})
		}
		return map[string]interface{}{
			"peerId":   peerHex,
			"peerName": shortHex(peerHex),
			"messages": msgs,
		}, nil
	})
}

// getPeers returns known peers (currently those with whom we have observed
// message activity). In a fuller build this would also include active
// connections from the Minerva discovery layer.
// Mercury.getPeers() -> Promise<[{id, name, online, latency}]>
func (b *jsBridge) getPeers(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		meHex := b.pubHex()
		seen := map[string]bool{}
		out := []map[string]interface{}{}
		b.mu.RLock()
		peers := make([]string, 0, len(b.peerActivity))
		for peer := range b.peerActivity {
			peers = append(peers, peer)
		}
		b.mu.RUnlock()
		for _, peerHex := range peers {
			if peerHex == meHex || seen[peerHex] {
				continue
			}
			seen[peerHex] = true
			out = append(out, map[string]interface{}{
				"id":      peerHex,
				"name":    shortHex(peerHex),
				"online":  false,
				"latency": "-",
			})
		}
		return out, nil
	})
}

// --- Reputation extensions ---

// getReviews returns all reviews for a seller.
// Mercury.getReviews(sellerPubkey) -> Promise<[{author, rating, text, date}]>
func (b *jsBridge) getReviews(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getReviews: requires sellerPubkey")
		}
		pkHex := args[0].String()
		pk, err := hex.DecodeString(pkHex)
		if err != nil {
			return nil, fmt.Errorf("getReviews: invalid hex: %w", err)
		}
		reviews := b.reviewSvc.ForSeller(ed25519.PublicKey(pk))
		out := []map[string]interface{}{}
		for _, r := range reviews {
			author := hex.EncodeToString(r.ReviewerPubKey)
			text := r.Body
			if r.Title != "" {
				text = r.Title + " — " + r.Body
			}
			out = append(out, map[string]interface{}{
				"author":     author,
				"authorName": shortHex(author),
				"rating":     r.Rating,
				"text":       text,
				"date":       r.Timestamp.Format("2006-01-02"),
			})
		}
		return out, nil
	})
}

// --- Profiles ---

// updateProfile updates and publishes the current user's profile. Accepts
// {name|displayName, bio, avatarCid, location}.
// Mercury.updateProfile(data) -> Promise<{pubKey}>
func (b *jsBridge) updateProfile(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 || args[0].IsNull() || args[0].IsUndefined() {
			return nil, fmt.Errorf("updateProfile: requires profile object")
		}
		p := args[0]
		now := time.Now()
		prof := profile.UserProfile{
			PubKey:    b.identityPub,
			JoinedAt:  b.joinedAt,
			UpdatedAt: now,
		}
		if prof.JoinedAt.IsZero() {
			prof.JoinedAt = now
		}
		if v := p.Get("name"); !v.IsUndefined() && !v.IsNull() {
			prof.Name = v.String()
		}
		if v := p.Get("displayName"); !v.IsUndefined() && !v.IsNull() {
			prof.Name = v.String()
		}
		if v := p.Get("bio"); !v.IsUndefined() && !v.IsNull() {
			prof.Bio = v.String()
		}
		if v := p.Get("avatarCid"); !v.IsUndefined() && !v.IsNull() {
			prof.AvatarCID = v.String()
		}
		if v := p.Get("location"); !v.IsUndefined() && !v.IsNull() {
			prof.Location = v.String()
		}
		if err := prof.Sign(b.identityPriv); err != nil {
			return nil, fmt.Errorf("updateProfile: sign: %w", err)
		}
		if err := b.profService.Set(prof); err != nil {
			return nil, fmt.Errorf("updateProfile: %w", err)
		}
		b.mu.Lock()
		b.currentName = prof.Name
		b.mu.Unlock()
		b.publishState()
		return map[string]interface{}{
			"pubKey": hex.EncodeToString(b.identityPub),
		}, nil
	})
}

// messageText reads a Conversation message through DecryptBody, which
// returns the plaintext the Conversation keeps for its own sent messages
// and the ratchet messages it opened; a message that does not open reads
// as empty text, never as its ciphertext.
func messageText(conv *minerva_messaging.Conversation, m minerva_messaging.Message) string {
	if conv == nil {
		return ""
	}
	plain, err := conv.DecryptBody(&m)
	if err != nil {
		return ""
	}
	return string(plain)
}

// --- Peer presence ---

// getPeerPresence returns {online, lastSeen} for a peer pubkey, derived from
// PEXManager.KnownPeers() (gossip last-seen) combined with the local
// peerActivity map (most-recent inbound message timestamp). A peer is
// considered online when either signal is fresher than peerOnlineWindow.
// Mercury.getPeerPresence(pubkey) -> Promise<{online, lastSeen}>
func (b *jsBridge) getPeerPresence(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getPeerPresence: requires pubkey")
		}
		pubHex := strings.ToLower(args[0].String())

		var lastSeen time.Time

		// PEX-manager last-seen: scan KnownPeers for an entry whose NodeID
		// matches the requested pubkey hex.
		if pex := b.engine.PEXManager(); pex != nil {
			for _, e := range pex.KnownPeers() {
				if strings.EqualFold(e.NodeID, pubHex) {
					if e.SignedAt.After(lastSeen) {
						lastSeen = e.SignedAt
					}
					break
				}
			}
		}

		// Whisper recent-activity tracker: most recent inbound message.
		b.mu.RLock()
		if t, ok := b.peerActivity[pubHex]; ok && t.After(lastSeen) {
			lastSeen = t
		}
		b.mu.RUnlock()

		online := false
		var lastSeenStr string
		if !lastSeen.IsZero() {
			lastSeenStr = lastSeen.UTC().Format(time.RFC3339)
			if time.Since(lastSeen) < peerOnlineWindow {
				online = true
			}
		}
		return map[string]interface{}{
			"online":   online,
			"lastSeen": lastSeenStr,
		}, nil
	})
}

// peerOnlineWindow is the freshness window beyond which a peer is reported
// offline regardless of whether we've ever seen them.
const peerOnlineWindow = 5 * time.Minute
