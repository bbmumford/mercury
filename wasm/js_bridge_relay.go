//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/arbitration"
	"github.com/bbmumford/mercury/discovery"
	"github.com/bbmumford/mercury/profile"
	"github.com/bbmumford/mercury/reputation"

	minerva_identity "github.com/bbmumford/minerva/identity"
	minerva_messaging "github.com/bbmumford/minerva/messaging"
	minerva_sdk "github.com/bbmumford/minerva/sdk"

	plutusArb "github.com/bbmumford/plutus/arbitrator"
	plutusRep "github.com/bbmumford/plutus/reputation"

	"github.com/bbmumford/ledger/cache"
)

// netServices are the bridge's services that carry topics on a swarm node.
type netServices struct {
	repSvc      *plutusRep.ReputationService
	reviewSvc   *reputation.ReviewService
	mercuryRep  *reputation.MercuryReputation
	arbReg      *plutusArb.ArbitratorRegistry
	arbService  *arbitration.ArbitrationService
	disputeMgr  *arbitration.DisputeManager
	catMgr      *discovery.CategoryManager
	profService *profile.ProfileService
}

// newNetServices builds the network services on node; a nil node keeps them
// local.
func newNetServices(node minerva_sdk.MarketNode) netServices {
	s := netServices{
		repSvc:      plutusRep.NewReputationService(node, nil),
		reviewSvc:   reputation.NewReviewService(node),
		arbReg:      plutusArb.NewArbitratorRegistry(node, (*cache.DirectoryCache)(nil)),
		catMgr:      discovery.NewCategoryManager(node),
		profService: profile.NewProfileService(node),
	}
	s.mercuryRep = reputation.NewMercuryReputation(s.repSvc, s.reviewSvc)
	s.arbService = arbitration.NewArbitrationService(s.arbReg, node)
	s.disputeMgr = arbitration.NewDisputeManager(s.arbService)
	return s
}

// close releases the services' subscriptions on their node.
func (s netServices) close() {
	s.repSvc.Close()
	s.reviewSvc.Close()
	s.arbReg.Close()
	s.catMgr.Close()
	s.profService.Close()
}

// newMessenger builds the Minerva Messenger for the identity (pub, priv) over
// node's swarm transport, or over a local bus when node is nil. The identity
// is passed through a KeypairIdentity, which exposes Sign / Public / Private
// to the Messenger.
func newMessenger(pub ed25519.PublicKey, priv ed25519.PrivateKey, node minerva_sdk.MarketNode) (*minerva_messaging.Messenger, error) {
	ident := &minerva_messaging.KeypairIdentity{
		KP: &minerva_identity.Keypair{
			PublicKey:  pub,
			PrivateKey: priv,
		},
	}
	var trans minerva_messaging.Transport = minerva_messaging.NewLocalBus()
	if node != nil {
		trans = minerva_sdk.NewSwarmTransport(node)
	}
	return minerva_messaging.NewMessenger(ident, trans)
}

// attach builds the network services and the messenger on node (nil: local)
// and puts them in place of the current ones, whose subscriptions it
// releases and whose conversations it closes. State the previous services
// held (cached profiles and reviews, category listings) is learned again
// from node: profiles and reviews are replayed from their keyed slots.
func (b *jsBridge) attach(node minerva_sdk.MarketNode) error {
	b.mu.RLock()
	pub, priv := b.identityPub, b.identityPriv
	b.mu.RUnlock()
	messenger, err := newMessenger(pub, priv, node)
	if err != nil {
		return fmt.Errorf("init messenger: %w", err)
	}
	s := newNetServices(node)

	b.mu.Lock()
	old := netServices{repSvc: b.plutusRepSvc, reviewSvc: b.reviewSvc, mercuryRep: b.mercuryRep, arbReg: b.plutusArbReg,
		arbService: b.arbService, disputeMgr: b.disputeMgr, catMgr: b.catMgr, profService: b.profService}
	hadOld := b.reviewSvc != nil
	b.plutusRepSvc, b.reviewSvc, b.mercuryRep = s.repSvc, s.reviewSvc, s.mercuryRep
	b.plutusArbReg, b.arbService, b.disputeMgr = s.arbReg, s.arbService, s.disputeMgr
	b.catMgr, b.profService = s.catMgr, s.profService
	b.swapMessengerLocked(messenger)
	b.mu.Unlock()
	if hadOld {
		old.close()
	}
	return nil
}

// swapMessengerLocked puts m in place of the current messenger, closing its
// conversations and clearing the per-channel state. b.mu is held.
func (b *jsBridge) swapMessengerLocked(m *minerva_messaging.Messenger) {
	if b.messenger != nil {
		_ = b.messenger.Close()
	}
	for _, unsub := range b.convSubs {
		if unsub != nil {
			unsub()
		}
	}
	b.convSubs = make(map[minerva_messaging.ChannelID]func())
	b.messenger = m
}

// relayDialTimeout bounds opening the relay's WebSocket; JoinRelay bounds
// the hello that follows (minerva_sdk.RelayHelloTimeout).
const relayDialTimeout = 10 * time.Second

// connectRelay joins the mesh through the relay at args[0] (a ws:// or
// wss:// URL): it opens the relay's WebSocket, joins through it with a node
// keyed by the bridge's identity (a browser has no device key, so the node's
// key is the minerva identity), and moves the network services and the
// messenger onto that node. The node admits any record whose signature and
// key binding verify; each service verifies its payload's author signature.
// Mercury.connectRelay(url) -> Promise<{relay}>
func (b *jsBridge) connectRelay(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("connectRelay: requires a relay URL")
		}
		b.mu.RLock()
		connected := b.relay != nil
		kp := &minerva_identity.Keypair{PublicKey: b.identityPub, PrivateKey: b.identityPriv}
		b.mu.RUnlock()
		if connected {
			return nil, fmt.Errorf("connectRelay: already connected; disconnectRelay first")
		}
		ctx, cancel := context.WithTimeout(context.Background(), relayDialTimeout)
		conn, err := minerva_sdk.DialRelay(ctx, args[0].String())
		cancel()
		if err != nil {
			return nil, fmt.Errorf("connectRelay: %w", err)
		}
		// The session lives until disconnectRelay closes it or the relay
		// connection ends, so it rides on no deadline of its own.
		session, err := minerva_sdk.JoinRelay(context.Background(), kp, conn)
		if err != nil {
			return nil, fmt.Errorf("connectRelay: %w", err)
		}
		if err := b.attach(session.Node()); err != nil {
			_ = session.Close()
			return nil, fmt.Errorf("connectRelay: %w", err)
		}
		b.mu.Lock()
		b.relay = session
		b.mu.Unlock()
		return map[string]interface{}{"relay": string(session.Relay())}, nil
	})
}

// disconnectRelay moves the network services and the messenger back to
// local and closes the relay session, which stops its node and ends the
// connection.
// Mercury.disconnectRelay() -> Promise<void>
func (b *jsBridge) disconnectRelay(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		return nil, b.leaveRelay()
	})
}

// leaveRelay is disconnectRelay's work; with no relay it does nothing.
func (b *jsBridge) leaveRelay() error {
	b.mu.Lock()
	session := b.relay
	b.relay = nil
	b.mu.Unlock()
	if session == nil {
		return nil
	}
	err := b.attach(nil)
	_ = session.Close()
	return err
}
