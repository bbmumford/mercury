// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bbmumford/diststore/chunker"
	"github.com/bbmumford/diststore/onchain"
	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/mercury/store"
	"github.com/bbmumford/plutus"
)

// PinningConfig is paid pinning on this node. The replicator side runs only
// when the operator turns Policy.Enabled on (off by default); it then
// offers on every request Policy admits, bonds through Config.EscrowClient
// and checks awarded escrows with Verifier. The seller side runs when
// Factories names at least one chain's escrow factory; PinListing then pins
// a digital good's content, and the keeper releases weekly fees through
// Config.EscrowClient.
//
// Escrows names each chain's escrow factory, token and gas price ceiling
// instead of a client: with Config.EscrowClient nil the runtime then builds
// every chain's escrow and factory clients from the Plutus SDK (signed with
// the wallet's chain key and sent and read through the witnesses, so the node
// needs no chain RPC), routes escrow calls by address to their chain, and
// fills Verifier, Factories and each chain's payout address (the wallet's
// address there) when they are unset; a configured payout address that is
// not the wallet's is refused, since the wallet signs the bond.
type PinningConfig struct {
	Policy          onchain.PinPolicyConfig
	PayoutAddresses map[string]string
	Verifier        onchain.EscrowVerifier
	Factories       map[string]onchain.EscrowFactory
	Escrows         map[string]plutus.RelayEscrowContracts
	// PaymentChains are the chains a request accepts, in preference order;
	// empty means every chain in Factories.
	PaymentChains []string
}

// DigitalGoodRecordType is the record type of a pinned digital good, which
// a replicator's AllowedRecordTypes may name.
const DigitalGoodRecordType = "digital-good"

// Bounds of the replicator side: requests and awards handled at once (more
// are dropped; other replicators answer), and the keeper's tick.
const (
	maxPinHandling    = 4
	pinHandleTimeout  = 10 * time.Minute
	keeperInterval    = time.Hour
	pinResumeInterval = 5 * time.Minute
)

// holdingAnswerInterval paces the replicator's challenge responder: the
// escrow's response window is 24 h, so every open challenge is seen many
// times before it closes.
var holdingAnswerInterval = 30 * time.Minute

// heldBlobs is the blob store as the challenge responder uses it: pin a
// holding for its term, read its content back.
type heldBlobs interface {
	Pin(cid string, until time.Time)
	Get(ctx context.Context, cid string) ([]byte, error)
}

// wireEscrowContracts builds the escrow router from Pinning.Escrows (see
// PinningConfig) when they are set.
func (r *Runtime) wireEscrowContracts() error {
	p := &r.cfg.Pinning
	if len(p.Escrows) == 0 {
		return nil
	}
	if r.cfg.EscrowClient != nil {
		return errors.New("mesh: configure either EscrowClient or Pinning.Escrows, not both")
	}
	if r.plutus == nil {
		return errors.New("mesh: Pinning.Escrows needs the Plutus SDK")
	}
	payouts := make(map[string]string, len(p.Escrows))
	for chain := range p.Escrows {
		own, err := r.plutus.ChainAddress(chain)
		if err != nil {
			return fmt.Errorf("mesh: the wallet's address on %s: %w", chain, err)
		}
		if set := p.PayoutAddresses[chain]; set != "" && !strings.EqualFold(set, own) {
			return fmt.Errorf("mesh: payout address %s on %s is not the wallet's %s, which signs the bond", set, chain, own)
		}
		payouts[chain] = own
	}
	router, err := newEscrowRouter(r.plutus, p.Escrows, r.cfg.DataDir, r.escrowChainOf, r.status.recordError)
	if err != nil {
		return err
	}
	for chain, addr := range p.PayoutAddresses {
		if _, mine := payouts[chain]; !mine {
			payouts[chain] = addr
		}
	}
	p.PayoutAddresses = payouts
	r.cfg.EscrowClient = router
	if p.Verifier == nil {
		p.Verifier = router
	}
	if len(p.Factories) == 0 {
		p.Factories = make(map[string]onchain.EscrowFactory, len(router.factories))
		for chain, f := range router.factories {
			p.Factories[chain] = bookingFactory{chain: chain, f: f, router: router}
		}
	}
	return nil
}

// escrowChainOf is the chain an acceptance this node recorded names for an
// escrow address.
func (r *Runtime) escrowChainOf(address string) (string, bool) {
	h := r.holderRecord()
	if h == nil {
		return "", false
	}
	return h.chainOfEscrow(address)
}

// ErrPinningOff: PinListing on a node with no escrow factory configured.
var ErrPinningOff = errors.New("mesh: paid pinning has no escrow factory on this node")

// nodePublisher adapts the host's swarm node to onchain.PinPublisher: every
// pin message is a broadcast on its topic.
type nodePublisher struct{ node Node }

func (p nodePublisher) Publish(topic string, payload []byte) error {
	return swarmtopic.Broadcast(p.node, topic, payload)
}

// offerRouter delivers the offers arriving on TopicPinOffer to the Pinner
// collecting for their request.
type offerRouter struct {
	mu       sync.Mutex
	handlers map[string]func(onchain.PinOffer)
}

func (o *offerRouter) SubscribeOffers(requestID string, h func(onchain.PinOffer)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.handlers[requestID] = h
}

func (o *offerRouter) UnsubscribeOffers(requestID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.handlers, requestID)
}

func (o *offerRouter) OnBroadcast(_ string, _ string, payload []byte) {
	offer, err := onchain.DecodePinOffer(payload)
	if err != nil {
		return
	}
	o.mu.Lock()
	h := o.handlers[offer.RequestID]
	o.mu.Unlock()
	if h != nil {
		h(offer)
	}
}

// pinHandler runs the replicator's side of each request or award off the
// delivery goroutine, at most maxPinHandling at once, each bounded by
// pinHandleTimeout and by the runtime's context.
type pinHandler struct {
	ctx    context.Context
	slots  chan struct{}
	handle func(ctx context.Context, payload []byte)
}

func (h *pinHandler) OnBroadcast(_ string, _ string, payload []byte) {
	select {
	case h.slots <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-h.slots }()
		ctx, cancel := context.WithTimeout(h.ctx, pinHandleTimeout)
		defer cancel()
		h.handle(ctx, payload)
	}()
}

// startPinning wires paid pinning onto the host's node; see PinningConfig.
func (r *Runtime) startPinning(ctx context.Context) error {
	p := r.cfg.Pinning
	if r.plutus == nil {
		return errors.New("mesh: paid pinning requires the Plutus SDK")
	}
	pub := nodePublisher{node: r.cfg.Node}
	key := r.plutus.IdentityKey
	if len(p.Factories) > 0 {
		router := &offerRouter{handlers: make(map[string]func(onchain.PinOffer))}
		if err := r.subscribe(onchain.TopicPinOffer, router); err != nil {
			return err
		}
		pinner, err := onchain.NewPinner(pub, router, onchain.PinnerConfig{IdentityKey: key, Factories: p.Factories})
		if err != nil {
			return err
		}
		var keeper *onchain.Keeper
		if r.cfg.EscrowClient != nil {
			keeper, err = onchain.NewKeeper(r.cfg.EscrowClient, nil,
				jsonFileStore[onchain.KeptEscrow]{path: filepath.Join(r.cfg.DataDir, "pinning-keeper.json")})
			if err != nil {
				return err
			}
			go keeper.Run(ctx, keeperInterval)
		}
		r.mu.Lock()
		r.pinner, r.keeper = pinner, keeper
		r.mu.Unlock()
	}
	if !p.Policy.Enabled {
		return nil
	}
	answerer, ok := r.cfg.EscrowClient.(challengeAnswerer)
	if r.cfg.EscrowClient != nil && !ok {
		return errors.New("mesh: replicating pins needs an escrow client that answers storage challenges (AnswerChallengeAt)")
	}
	if r.cfg.EscrowClient == nil || p.Verifier == nil || r.blobStore == nil || r.blobFetcher == nil {
		return errors.New("mesh: replicating pins needs EscrowClient, Pinning.Verifier and the blob store and fetcher (EnableReplication or EnableBlobProvider)")
	}
	blobs, fetcher := r.blobStore, r.blobFetcher
	acceptor, err := onchain.NewPinAcceptor(onchain.PinAcceptorConfig{
		PeerID:             hex.EncodeToString(r.plutus.PublicKey()),
		IdentityKey:        key,
		Policy:             p.Policy,
		PayoutAddresses:    p.PayoutAddresses,
		CurrentPinnedBytes: blobs.Bytes,
		SellerReputation:   r.sellerReputation,
		Fetch: func(ctx context.Context, cid string) error {
			return fetchAndHold(ctx, cid, blobs.Has, fetcher.Fetch, blobs.Put)
		},
		Holds:    blobs.Has,
		Content:  blobs.Get,
		Journal:  jsonFileStore[onchain.PinWork]{path: filepath.Join(r.cfg.DataDir, "pinning-work.json")},
		Holdings: jsonFileStore[onchain.Holding]{path: filepath.Join(r.cfg.DataDir, "pinning-holdings.json")},
	}, r.cfg.EscrowClient, p.Verifier, pub)
	if err != nil {
		return err
	}
	requests := &pinHandler{ctx: ctx, slots: make(chan struct{}, maxPinHandling), handle: func(ctx context.Context, b []byte) {
		if req, err := onchain.DecodePinRequest(b); err == nil {
			_, _ = acceptor.HandlePinRequest(ctx, req)
		}
	}}
	awards := &pinHandler{ctx: ctx, slots: make(chan struct{}, maxPinHandling), handle: func(ctx context.Context, b []byte) {
		if award, err := onchain.DecodePinAward(b); err == nil {
			if _, err := acceptor.HandleAward(ctx, award); err != nil && !errors.Is(err, onchain.ErrNotOffered) && !errors.Is(err, onchain.ErrNotAwarded) {
				r.status.recordError(fmt.Errorf("mesh: pin award %s: %w", award.RequestID, err))
			}
			pinHoldings(blobs, acceptor.Holdings())
		}
	}}
	if err := r.subscribe(onchain.TopicPinRequest, requests); err != nil {
		return err
	}
	if err := r.subscribe(onchain.TopicPinAward, awards); err != nil {
		return err
	}
	go r.resumePinWork(ctx, acceptor)
	go r.answerHoldings(ctx, acceptor, answerer, blobs)
	return nil
}

// pinHoldings protects each holding's content in the blob store for its term.
func pinHoldings(blobs heldBlobs, held []onchain.Holding) {
	for _, h := range held {
		blobs.Pin(h.CID, h.Until)
	}
}

// answerHoldings is the replicator's challenge responder: now and every
// holdingAnswerInterval until ctx ends, each holding is pinned for its term
// and its escrow's open challenge, if any, answered from the held content.
func (r *Runtime) answerHoldings(ctx context.Context, a *onchain.PinAcceptor, ans challengeAnswerer, blobs heldBlobs) {
	t := time.NewTicker(holdingAnswerInterval)
	defer t.Stop()
	for {
		r.answerHoldingsOnce(ctx, a.Holdings(), ans, blobs)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// answerHoldingsOnce is one responder pass; errors go to Status.
func (r *Runtime) answerHoldingsOnce(ctx context.Context, held []onchain.Holding, ans challengeAnswerer, blobs heldBlobs) {
	pinHoldings(blobs, held)
	for _, h := range held {
		content, err := blobs.Get(ctx, h.CID)
		if err != nil {
			r.status.recordError(fmt.Errorf("mesh: held %s for escrow %s: %w", h.CID, h.EscrowAddress, err))
			continue
		}
		if _, err := ans.AnswerChallengeAt(ctx, h.EscrowAddress, content); err != nil {
			r.status.recordError(fmt.Errorf("mesh: storage challenge on escrow %s: %w", h.EscrowAddress, err))
		}
	}
}

// resumePinWork works again, now and every pinResumeInterval until ctx
// ends, on awards whose steps failed or were cut off by a restart.
func (r *Runtime) resumePinWork(ctx context.Context, a *onchain.PinAcceptor) {
	t := time.NewTicker(pinResumeInterval)
	defer t.Stop()
	for {
		for _, err := range a.Resume(ctx) {
			r.status.recordError(fmt.Errorf("mesh: pin work: %w", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// fetchAndHold makes the node's store hold cid: unless it already does, the
// content is fetched from its holders and stored, and the store must then
// report holding it under the same CID. A store that silently fails to keep
// a fetched copy would leave a bonded replicator unable to answer challenges.
func fetchAndHold(ctx context.Context, cid string, has func(context.Context, string) (bool, error),
	fetch func(context.Context, string) ([]byte, error), put func(context.Context, []byte) (string, error)) error {
	if held, err := has(ctx, cid); err == nil && held {
		return nil
	}
	data, err := fetch(ctx, cid)
	if err != nil {
		return err
	}
	stored, err := put(ctx, data)
	if err != nil {
		return fmt.Errorf("mesh: store %s: %w", cid, err)
	}
	if stored != cid {
		return fmt.Errorf("mesh: fetched content for %s stores as %s", cid, stored)
	}
	if held, err := has(ctx, cid); err != nil || !held {
		return fmt.Errorf("mesh: the store does not hold %s after storing it (%v)", cid, err)
	}
	return nil
}

// sellerReputation is a seller's standing as this node's reputation service
// holds it: the positive rate of the signed trade records counterparties
// published about the seller's key, known once it has any.
func (r *Runtime) sellerReputation(seller ed25519.PublicKey) (float64, bool) {
	if r.plutus == nil || r.plutus.ReputationService == nil {
		return 0, false
	}
	s := r.plutus.ReputationService.Score(seller)
	return s.PositiveRate, s.TotalTrades > 0
}

// PinListing pins a digital good's content on paid replicators under the
// listing's terms (store.PinTerms, defaults filled): it reads the content's
// size from the blob store, requests, funds one escrow per picked offer
// through the factory, publishes the award and has the keeper release each
// escrow's weekly fee. Returns the award.
func (r *Runtime) PinListing(ctx context.Context, l *store.Listing) (onchain.PinAward, error) {
	r.mu.Lock()
	pinner, keeper, blobs := r.pinner, r.keeper, r.blobStore
	r.mu.Unlock()
	if pinner == nil {
		return onchain.PinAward{}, ErrPinningOff
	}
	if l == nil || !l.Digital || l.DigitalCID == "" {
		return onchain.PinAward{}, errors.New("mesh: only a digital good's content is pinned")
	}
	if blobs == nil {
		return onchain.PinAward{}, errors.New("mesh: pinning a listing needs the blob store")
	}
	data, err := blobs.Get(ctx, l.DigitalCID)
	if err != nil {
		return onchain.PinAward{}, fmt.Errorf("mesh: read %s: %w", l.DigitalCID, err)
	}
	terms, err := l.Pinning.Resolve(int64(len(data)))
	if err != nil {
		return onchain.PinAward{}, err
	}
	root, err := onchain.ContentRoot(data)
	if err != nil {
		return onchain.PinAward{}, fmt.Errorf("mesh: content root of %s: %w", l.DigitalCID, err)
	}
	chains := r.cfg.Pinning.PaymentChains
	if len(chains) == 0 {
		for c := range r.cfg.Pinning.Factories {
			chains = append(chains, c)
		}
		sort.Strings(chains)
	}
	award, err := pinner.Pin(ctx, onchain.PinRequestParams{
		RequestID:             fmt.Sprintf("%s-%d", l.ID, time.Now().UnixMilli()),
		CID:                   l.DigitalCID,
		Duration:              time.Duration(terms.Weeks) * 7 * 24 * time.Hour,
		ReplicationFactor:     terms.Copies,
		FeePerReplicator:      new(big.Int).SetUint64(terms.FeePerCopy),
		AcceptedPaymentChains: chains,
		RecordType:            DigitalGoodRecordType,
		SizeBytes:             int64(len(data)),
		PieceSizeBytes:        int64(chunker.PieceSize),
		ContentRoot:           root,
	})
	if keeper != nil {
		for _, e := range award.Escrows {
			if terr := keeper.Track(e.EscrowAddress, time.UnixMilli(award.AwardedAtUnixMs), terms.Weeks); terr != nil {
				err = errors.Join(err, fmt.Errorf("mesh: keep %s: %w", e.EscrowAddress, terr))
			}
		}
	}
	return award, err
}
