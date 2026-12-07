//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/arbitration"
	"github.com/bbmumford/mercury/discovery"
	"github.com/bbmumford/mercury/order"
	"github.com/bbmumford/mercury/profile"
	"github.com/bbmumford/mercury/reputation"
	"github.com/bbmumford/mercury/store"

	minerva_identity "github.com/bbmumford/minerva/identity"
	minerva_messaging "github.com/bbmumford/minerva/messaging"

	plutusArb "github.com/bbmumford/plutus/arbitrator"
	"github.com/bbmumford/plutus/escrow"
	plutusObs "github.com/bbmumford/plutus/observability"
	plutusRep "github.com/bbmumford/plutus/reputation"
	"github.com/bbmumford/plutus/settle"

	"github.com/bbmumford/ledger/cache"

	"github.com/bbmumford/whisper"
)

// conversationChannelID returns the deterministic ChannelID for a 1:1 chat
// between peers a and b. Both sides compute the same ID so they open the
// same Minerva Conversation.
func conversationChannelID(a, b ed25519.PublicKey) minerva_messaging.ChannelID {
	aHex := hex.EncodeToString(a)
	bHex := hex.EncodeToString(b)
	if aHex > bHex {
		aHex, bHex = bHex, aHex
	}
	return minerva_messaging.ChannelID("mercury.dm." + aHex + ":" + bHex)
}

// jsBridge holds the WASM-side state for the Mercury JS bridge.
type jsBridge struct {
	mu sync.RWMutex

	// Handle counters
	nextStoreHandle atomic.Int64
	nextOrderHandle atomic.Int64

	// Handle maps
	stores map[int64]*storeState
	orders map[int64]*orderState

	// Persistent identity keypair for message signing, reviews, and profiles.
	identityPub  ed25519.PublicKey
	identityPriv ed25519.PrivateKey

	// Current user's BIP39 mnemonic (kept in memory only while unlocked).
	// Empty if the identity was generated from raw randomness or logged out.
	mnemonic string

	// authenticated is true once an identity has been created/imported/unlocked.
	authenticated bool

	// Display name / profile set on the current user.
	currentName string

	// Handle of the "own" store for the current user (listings they sell).
	// -1 if no store has been created yet.
	myStoreHandle int64

	// Joined timestamp for the current identity.
	joinedAt time.Time

	// Registered passkey metadata. Each entry: id, label, createdAt.
	// The actual passkey material lives in the browser's credential store.
	passkeys []passkeyRecord

	// Filed disputes keyed by case ID.
	disputes map[string]*arbitration.DisputeCase

	// Shared services
	engine       *whisper.Engine
	orderMgr     *order.OrderManager
	searchIdx    *discovery.SearchIndex
	catMgr       *discovery.CategoryManager
	messenger    *minerva_messaging.Messenger
	profService  *profile.ProfileService
	reviewSvc    *reputation.ReviewService
	mercuryRep   *reputation.MercuryReputation
	feeCalc      *settle.FeeCalculator
	arbService   *arbitration.ArbitrationService
	disputeMgr   *arbitration.DisputeManager
	plutusArbReg *plutusArb.ArbitratorRegistry

	// convSubs tracks registered Conversation.Subscribe handles so the UI
	// receives fan-out when a peer sends to us. Keyed by ChannelID string;
	// populated lazily when openOrAttachConversation is called.
	convSubs map[minerva_messaging.ChannelID]func()

	// peerActivity tracks the last time we observed activity from a peer
	// (incoming message, gossip, etc.). Used by getPeerPresence as a
	// secondary "last seen" signal alongside the PEX manager's KnownPeers.
	peerActivity map[string]time.Time
}

// passkeyRecord is per-passkey metadata held on the WASM side.
// The actual WebAuthn credential lives in the browser credential store;
// we only track labels and creation times for UI display.
type passkeyRecord struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"createdAt"`
}

// storeState holds per-store state on the WASM side.
type storeState struct {
	manager *store.StoreManager
	privKey ed25519.PrivateKey
}

// orderState holds per-order handle state on the WASM side.
type orderState struct {
	orderID     string
	storeHandle int64
	intent      interface{} // raw JS params preserved for reference
}

func newJSBridge() *jsBridge {
	engine := whisper.NewEngine()

	// Generate a persistent identity keypair for the bridge lifetime.
	identityPub, identityPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic("mercury/wasm: generate identity key: " + err.Error())
	}

	// Build reputation from Plutus + Mercury layers
	plutusRepSvc := plutusRep.NewReputationService(engine, nil)
	reviewSvc := reputation.NewReviewService(engine)
	mercuryRep := reputation.NewMercuryReputation(plutusRepSvc, reviewSvc)

	// Wire the arbitration service onto a Plutus arbitrator registry so the
	// bridge can answer getArbitrators() / submitEvidence().
	plutusArbReg := plutusArb.NewArbitratorRegistry(engine, (*cache.DirectoryCache)(nil))
	arbService := arbitration.NewArbitrationService(plutusArbReg, engine)
	disputeMgr := arbitration.NewDisputeManager(arbService)

	// Build a Minerva Messenger over a WhisperTransport so the WASM bridge
	// uses the exact same messaging stack as the native SDK. The identity
	// is the bridge's persistent keypair; passing it through a
	// KeypairIdentity exposes Sign / Public / Private to the Messenger.
	ident := &minerva_messaging.KeypairIdentity{
		KP: &minerva_identity.Keypair{
			PublicKey:  identityPub,
			PrivateKey: identityPriv,
		},
	}
	trans := minerva_messaging.NewWhisperTransport(engine)
	messenger, err := minerva_messaging.NewMessenger(ident, trans)
	if err != nil {
		panic("mercury/wasm: init messenger: " + err.Error())
	}

	// Observability: mirror the MessagingSentCount metric on every send
	// so OTel counters match the native SDK. The hook is idempotent and
	// nil-safe so it is fine to register unconditionally at bridge init.
	minerva_messaging.SetMessageSentHook(func(ctx context.Context) {
		plutusObs.MessagingSentCount().Add(ctx, 1)
	})

	b := &jsBridge{
		stores:        make(map[int64]*storeState),
		orders:        make(map[int64]*orderState),
		identityPub:   identityPub,
		identityPriv:  identityPriv,
		myStoreHandle: -1,
		passkeys:      []passkeyRecord{},
		disputes:      make(map[string]*arbitration.DisputeCase),
		engine:        engine,
		orderMgr:      order.NewOrderManager(),
		searchIdx:     discovery.NewSearchIndex(),
		catMgr:        discovery.NewCategoryManager(engine),
		messenger:     messenger,
		profService:   profile.NewProfileService(engine),
		reviewSvc:     reviewSvc,
		mercuryRep:    mercuryRep,
		feeCalc:       settle.NewFeeCalculator(),
		arbService:    arbService,
		disputeMgr:    disputeMgr,
		plutusArbReg:  plutusArbReg,
		convSubs:      make(map[minerva_messaging.ChannelID]func()),
		peerActivity:  make(map[string]time.Time),
	}

	return b
}

// openOrAttachConversation resolves (or opens) the 1:1 Conversation with
// peer and installs an activity-tracking subscriber exactly once per
// ChannelID so getPeerPresence sees a meaningful lastSeen.
func (b *jsBridge) openOrAttachConversation(peer ed25519.PublicKey) (*minerva_messaging.Conversation, error) {
	chanID := conversationChannelID(b.identityPub, peer)
	peerID := minerva_messaging.PeerIDFromBytes(peer)
	conv, err := b.messenger.OpenConversation(chanID, []minerva_messaging.PeerID{peerID})
	if err != nil {
		return nil, err
	}

	// Attach a single subscriber per channel. Repeat calls are idempotent:
	// the convSubs map guards against duplicate activity double-counts.
	b.mu.Lock()
	_, alreadyAttached := b.convSubs[chanID]
	if !alreadyAttached {
		// placeholder to claim the slot before releasing the lock
		b.convSubs[chanID] = func() {}
	}
	b.mu.Unlock()
	if alreadyAttached {
		return conv, nil
	}

	unsub := conv.Subscribe(func(m minerva_messaging.Message) {
		authorHex := string(m.Author)
		if authorHex == "" {
			return
		}
		b.mu.Lock()
		b.peerActivity[authorHex] = time.Now()
		b.mu.Unlock()
	})
	b.mu.Lock()
	b.convSubs[chanID] = unsub
	b.mu.Unlock()
	return conv, nil
}

// setIdentityFromSeed derives a deterministic Ed25519 keypair from a 64-byte
// BIP39 seed (the first 32 bytes are used as the ed25519 seed) and installs
// it as the current identity. Rebuilds the Minerva Messenger against the
// new identity so subsequent Conversations sign / decrypt with the right
// key.
func (b *jsBridge) setIdentityFromSeed(seed []byte) error {
	if len(seed) < ed25519.SeedSize {
		return fmt.Errorf("seed too short: need %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize])
	pub := priv.Public().(ed25519.PublicKey)

	ident := &minerva_messaging.KeypairIdentity{
		KP: &minerva_identity.Keypair{
			PublicKey:  pub,
			PrivateKey: priv,
		},
	}
	trans := minerva_messaging.NewWhisperTransport(b.engine)
	messenger, err := minerva_messaging.NewMessenger(ident, trans)
	if err != nil {
		return fmt.Errorf("rebuild messenger: %w", err)
	}

	b.mu.Lock()
	// Tear down the previous messenger's conversations (closes transport
	// subscriptions and clears per-channel state).
	if b.messenger != nil {
		_ = b.messenger.Close()
	}
	for _, unsub := range b.convSubs {
		if unsub != nil {
			unsub()
		}
	}
	b.convSubs = make(map[minerva_messaging.ChannelID]func())
	b.identityPub = pub
	b.identityPriv = priv
	b.messenger = messenger
	b.authenticated = true
	if b.joinedAt.IsZero() {
		b.joinedAt = time.Now()
	}
	b.mu.Unlock()
	return nil
}

// pubHex returns the current identity's hex-encoded public key.
func (b *jsBridge) pubHex() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return hex.EncodeToString(b.identityPub)
}

// promiseWrapper wraps an async Go operation as a JS Promise.
func promiseWrapper(fn func() (interface{}, error)) js.Value {
	handler := js.FuncOf(func(this js.Value, args []js.Value) interface{} {
		resolve := args[0]
		reject := args[1]
		go func() {
			result, err := fn()
			if err != nil {
				reject.Invoke(js.Global().Get("Error").New(err.Error()))
				return
			}
			resolve.Invoke(toJSValue(result))
		}()
		return nil
	})
	return js.Global().Get("Promise").New(handler)
}

// --- Utility functions ---

// toJSValue converts a Go value to a JS value.
func toJSValue(v interface{}) interface{} {
	if v == nil {
		return js.Null()
	}
	switch val := v.(type) {
	case string:
		return val
	case int64:
		return val
	case float64:
		return val
	case bool:
		return val
	case map[string]interface{}:
		data, err := json.Marshal(val)
		if err != nil {
			return js.Null()
		}
		return string(data)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return js.Null()
		}
		return string(data)
	}
}

// marshalListings converts a slice of listings to JSON-friendly maps.
func marshalListings(listings []*store.Listing) []map[string]interface{} {
	result := make([]map[string]interface{}, len(listings))
	for i, l := range listings {
		result[i] = map[string]interface{}{
			"id":          l.ID,
			"title":       l.Title,
			"description": l.Description,
			"price":       l.Price,
			"currency":    l.Currency,
			"category":    l.Category,
			"images":      l.Images,
			"digital":     l.Digital,
			"digitalCid":  l.DigitalCID,
			"createdAt":   l.CreatedAt.Format(time.RFC3339),
			"updatedAt":   l.UpdatedAt.Format(time.RFC3339),
		}
	}
	return result
}

// marshalConvMessages converts a Minerva Conversation history to the
// JSON-friendly shape the UI consumes. Every message, sent or received, is
// read through the Conversation's DecryptBody, which returns the plaintext
// it keeps for each message in History, so a re-render reads the same text.
func (b *jsBridge) marshalConvMessages(conv *minerva_messaging.Conversation, msgs []minerva_messaging.Message) []map[string]interface{} {
	result := make([]map[string]interface{}, 0, len(msgs))
	for _, m := range msgs {
		result = append(result, map[string]interface{}{
			"id":        string(m.ID),
			"from":      string(m.Author),
			"content":   messageText(conv, m),
			"timestamp": m.SentAt.Format(time.RFC3339),
		})
	}
	return result
}

// generateRandomID creates a cryptographically random hex ID using crypto/rand.
func generateRandomID() (string, error) {
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", fmt.Errorf("generate random ID: %w", err)
	}
	return hex.EncodeToString(idBytes[:]), nil
}

// generateListingID creates a unique listing ID.
func generateListingID() (string, error) {
	return generateRandomID()
}

// generateOrderID creates a unique order ID.
func generateOrderID() (string, error) {
	return generateRandomID()
}

// generateMessageID creates a unique message ID.
func generateMessageID() (string, error) {
	return generateRandomID()
}

// Ensure unused imports are referenced.
var (
	_ = escrow.StatusPending
)
