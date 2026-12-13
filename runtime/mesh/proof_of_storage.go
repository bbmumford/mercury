// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"errors"
	"log"
	"math/rand"
	"time"

	"github.com/bbmumford/diststore/onchain"
)

// challengeTickInterval is how often the challenger loop wakes to roll
// the stochastic dice.
const challengeTickInterval = 10 * time.Minute

// expectedChallengeInterval is the per-CID target inter-challenge time
// assumed by each tick's probability calculation.
const expectedChallengeInterval = 24 * time.Hour

// minKnownPeersForStochastic caps the "pretend there are many peers"
// divisor so a bootstrapping node still emits challenges at a sane
// rate.
const minKnownPeersForStochastic = 3

// proofChallengeResponseTimeout bounds the per-challenge wait.
const proofChallengeResponseTimeout = 45 * time.Second

// onChainChallengeWindow mirrors the PlutusStorageEscrow.sol
// CHALLENGE_WINDOW_SECONDS (24h). Must match the Solidity constant
// exactly — a smaller value risks firing expireChallenge before the
// contract is ready (which reverts with ChallengeWindowNotExpired),
// a larger value leaks the 10%-bounty opportunity to any other peer
// watching the same pin.
const onChainChallengeWindow = 24 * time.Hour

// onChainChallengeBuffer is added to onChainChallengeWindow when
// scheduling the expireChallenge call, defending against block-time
// drift / RPC clock skew. Empirically 5 minutes is plenty on every
// supported chain (Polygon ~2s blocks, Ethereum ~12s).
const onChainChallengeBuffer = 5 * time.Minute

// onChainMissReasons is the set of ChallengeResult.Reason values we
// treat as "replicator failed — escalate on-chain". Any other reason
// (e.g. transport:..., decode_error, cid_mismatch) may still be a
// local bug on the CHALLENGER side, so we don't slash over it.
var onChainMissReasons = map[string]struct{}{
	"timeout":        {},
	"sig_fail":       {},
	"nonce_mismatch": {},
	"wrong_hash":     {},
}

// startProofOfStorage brings up two loops:
//
//  1. Responder: answers plutus.blob.challenge requests addressed to this
//     node from the local blob store.
//
//  2. Challenger: periodically picks a CID from the local store and
//     issues a stochastic challenge, addressed to a random known holder.
//
// Returns an error only when a hard wiring problem prevents startup.
func (r *Runtime) startProofOfStorage(ctx context.Context) error {
	if r.blobStore == nil {
		return errors.New("mesh: proof-of-storage needs an active blob store")
	}
	if r.plutus == nil {
		return errors.New("mesh: proof-of-storage needs the plutus SDK")
	}
	if len(r.plutus.IdentityKey) == 0 {
		return errors.New("mesh: proof-of-storage needs an identity key")
	}

	responder, err := onchain.NewChallengeResponder(r.blobStore, onchain.ChallengeResponderConfig{
		PeerID:      r.peerIDOrEmpty(),
		IdentityKey: r.plutus.IdentityKey,
	})
	if err != nil {
		return err
	}
	if err := r.serveRequests(onchain.TopicBlobChallenge, responder); err != nil {
		return err
	}

	// The challenger asks the holders pin acceptances name.
	holders := newBlobHolders(r.plutus.PublicKey())
	if err := r.subscribe(onchain.TopicPinAccept, holders); err != nil {
		return err
	}
	r.mu.Lock()
	r.blobHolders = holders
	r.mu.Unlock()

	transport := &challengeTransport{
		node:  r.cfg.Node,
		topic: onchain.TopicBlobChallenge,
	}
	issuer, err := onchain.NewChallengeIssuerWithPieceSource(transport, r.blobStore, onchain.ChallengeIssuerConfig{
		IssuerPeerID:    r.peerIDOrEmpty(),
		ResponseTimeout: proofChallengeResponseTimeout,
	})
	if err != nil {
		return err
	}

	go r.runProofChallengerLoop(ctx, issuer)

	// Log a one-shot banner so operators can tell — from the first
	// boot log — whether on-chain miss submission is wired. A nil
	// EscrowClient is an explicit configuration, not a bug.
	if r.cfg.EscrowClient == nil {
		log.Printf("mesh: proof_of_storage: on-chain miss submission DISABLED (no EscrowClient configured)")
	} else {
		log.Printf("mesh: proof_of_storage: on-chain miss submission enabled")
	}
	return nil
}

// peerIDOrEmpty returns a best-effort PeerID string. Safe when the
// plutus identity key isn't fully derived yet.
func (r *Runtime) peerIDOrEmpty() string {
	pub := r.plutus.PublicKey()
	if len(pub) < 20 {
		return ""
	}
	const hex = "0123456789abcdef"
	buf := make([]byte, 40)
	for i, b := range pub[:20] {
		buf[2*i] = hex[b>>4]
		buf[2*i+1] = hex[b&0x0f]
	}
	return string(buf)
}

// runProofChallengerLoop is the stochastic challenge issuer. On each
// tick: respect the governor; enumerate CIDs; roll per-CID biased
// coin; pick a target peer; fire the challenge.
func (r *Runtime) runProofChallengerLoop(ctx context.Context, issuer *onchain.ChallengeIssuer) {
	ticker := time.NewTicker(challengeTickInterval)
	defer ticker.Stop()
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if r.throttled() {
			continue
		}
		r.runOneChallengeTick(ctx, issuer, rng)
	}
}

// runOneChallengeTick is factored out for test-friendliness.
func (r *Runtime) runOneChallengeTick(ctx context.Context, issuer *onchain.ChallengeIssuer, rng *rand.Rand) {
	holders := r.holderRecord()
	if holders == nil {
		return
	}
	cids := holders.cids()
	if len(cids) == 0 {
		return
	}
	knownPeers := holders.holderCount()
	if knownPeers < minKnownPeersForStochastic {
		knownPeers = minKnownPeersForStochastic
	}
	prob := float64(challengeTickInterval) / (float64(expectedChallengeInterval) * float64(knownPeers))
	if prob <= 0 {
		return
	}
	if prob > 1 {
		prob = 1
	}
	const maxPerTick = 4
	fired := 0
	for _, cid := range cids {
		if fired >= maxPerTick {
			break
		}
		if rng.Float64() >= prob {
			continue
		}
		peer := r.pickTargetPeer(cid, rng)
		if peer == "" {
			continue
		}
		ctxAttempt, cancel := context.WithTimeout(ctx, proofChallengeResponseTimeout+5*time.Second)
		res, err := issuer.Challenge(ctxAttempt, peer, cid)
		cancel()
		if err != nil {
			log.Printf("mesh: proof_of_storage: challenge error cid=%s peer=%s: %v", cid, peer, err)
			continue
		}
		fired++
		if !res.OK {
			log.Printf("mesh: proof_of_storage: miss cid=%s peer=%s reason=%s", cid, peer, res.Reason)
			r.escalateMissOnChain(ctx, cid, res)
		}
	}
}

// escalateMissOnChain kicks the on-chain bond-slashing flow for a
// miss that fits the slashable categories (timeout / sig_fail /
// nonce_mismatch / wrong_hash). Silently skipped when:
//
//   - no EscrowClient is configured (browser/WASM, or an operator
//     explicitly opted out),
//   - no escrow is known for the holder that missed (the resolver, by
//     default this node's holder record, has seen no acceptance from
//     that holder naming an escrow for this content),
//   - the miss reason is not in the slashable set (we don't escalate
//     transport-level failures — the bug is likely local).
//
// The on-chain challenge names no hash: the escrow picks a leaf of the file it
// committed to from a later block's hash, and the holder answers with that
// leaf and its Merkle path, so the challenger needs none of the content.
//
// On success, schedules an ExpireChallenge call 24h + buffer later
// via the in-memory expireScheduler. The schedule is best-effort —
// a process restart drops the queue. Any other peer that witnessed
// the same miss can file their own expireChallenge; the contract
// only allows one to succeed, so concurrent claims are wasteful
// but not dangerous.
func (r *Runtime) escalateMissOnChain(ctx context.Context, cid string, res onchain.ChallengeResult) {
	if r.cfg.EscrowClient == nil {
		return
	}
	resolver := r.escrowResolver()
	if resolver == nil {
		return
	}
	if _, slashable := onChainMissReasons[res.Reason]; !slashable {
		return
	}
	addr, ok := resolver.EscrowAddressFor(cid, res.PeerID)
	if !ok || addr == "" {
		// No known on-chain escrow for this CID (yet). Not an error —
		// opportunistic replication without paid pinning is the common
		// case.
		return
	}

	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	txHash, err := r.cfg.EscrowClient.OpenChallengeAt(openCtx, addr)
	cancel()
	if err != nil {
		log.Printf("mesh: proof_of_storage: openChallenge failed cid=%s addr=%s: %v",
			cid, addr, err)
		return
	}
	log.Printf("mesh: proof_of_storage: openChallenge tx=%s cid=%s addr=%s (expire in %s)",
		txHash, cid, addr, onChainChallengeWindow+onChainChallengeBuffer)

	// Schedule the expireChallenge call. In-memory scheduler; see
	// expireScheduler docs for the persistence trade-off.
	r.scheduleExpireChallenge(cid, addr)
}

// scheduleExpireChallenge posts an ExpireChallenge call 24h+buffer
// after the OpenChallenge fired. Uses time.AfterFunc backed by a
// package-internal map so multiple outstanding expirations don't
// leak goroutines on cancel.
//
// TRADE-OFF: Persistence gap. A restart between openChallenge and
// the scheduled expireChallenge drops the claim locally. Any other
// peer that observed the same miss (via their own proof-of-storage
// loop) can file their own expireChallenge — the contract accepts
// expireChallenge() from "anyone" — so the system is resilient in
// aggregate even though this single node forgoes the 10% bounty.
//
// A future improvement is to persist the scheduled expirations to
// disk (cf. the DistributionStore pattern used by fee distribution
// in witness/persistent_distribution_store.go). Tracked as a TODO.
func (r *Runtime) scheduleExpireChallenge(cid, addr string) {
	r.expireSchedMu.Lock()
	defer r.expireSchedMu.Unlock()
	if r.expireSched == nil {
		r.expireSched = make(map[string]*time.Timer)
	}
	// Cancel any prior timer for this escrow (idempotent under flapping).
	if old, ok := r.expireSched[addr]; ok {
		old.Stop()
	}
	delay := onChainChallengeWindow + onChainChallengeBuffer
	if hook := r.expireScheduleHook; hook != nil {
		// Tests inject a short-circuit clock.
		delay = hook(delay)
	}
	r.expireSched[addr] = time.AfterFunc(delay, func() {
		r.fireExpireChallenge(cid, addr)
	})
}

// fireExpireChallenge is the AfterFunc callback. Hydrates a fresh
// context (the tick context may have exited by now) and calls
// ExpireChallenge on the configured client, classifying benign
// reverts (replicator responded in time) as success-with-a-shrug.
func (r *Runtime) fireExpireChallenge(cid, addr string) {
	client := r.cfg.EscrowClient
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.backgroundCtxOrTODO(), 60*time.Second)
	defer cancel()
	txHash, err := client.ExpireChallengeAt(ctx, addr)
	if err != nil {
		if isBenignRevert(err) {
			log.Printf("mesh: proof_of_storage: expireChallenge no-op cid=%s (replicator responded in time): %v",
				cid, err)
			return
		}
		log.Printf("mesh: proof_of_storage: expireChallenge failed cid=%s: %v", cid, err)
		return
	}
	log.Printf("mesh: proof_of_storage: expireChallenge tx=%s cid=%s", txHash, cid)

	r.expireSchedMu.Lock()
	delete(r.expireSched, addr)
	r.expireSchedMu.Unlock()
}

// backgroundCtxOrTODO returns the runtime's live context if the
// process hasn't stopped; otherwise a fresh background context so
// the scheduled expire call can still reach the chain. (A stopped
// runtime may still want to flush its pending expirations on best-
// effort basis.)
func (r *Runtime) backgroundCtxOrTODO() context.Context {
	r.mu.Lock()
	ctx := r.runCtx
	r.mu.Unlock()
	if ctx != nil && ctx.Err() == nil {
		return ctx
	}
	return context.Background()
}

// isBenignRevert mirrors plutus/blob.IsBenignChallengeExpireRevert
// but without the blob-package dependency — mesh must stay
// chain-adapter-agnostic. Substring match is sufficient because the
// broadcaster wraps the reason in its own error message.
func isBenignRevert(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, needle := range benignRevertSubstrings {
		if containsASCII(msg, needle) {
			return true
		}
	}
	return false
}

var benignRevertSubstrings = []string{
	"ChallengeWindowNotExpired",
	"NoOpenChallenge",
}

func containsASCII(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// expireChallengeState holds the in-memory scheduler for
// expireChallenge timers. Kept in a tiny struct so the Runtime's
// own field block doesn't balloon. See Runtime struct in runtime.go
// for the field declarations.

// pickTargetPeer returns the swarm NodeID of a node recorded as holding cid,
// chosen at random, or "" when none is recorded.
func (r *Runtime) pickTargetPeer(cid string, rng *rand.Rand) string {
	holders := r.holderRecord()
	if holders == nil {
		return ""
	}
	peers := holders.holders(cid)
	if len(peers) == 0 {
		return ""
	}
	return peers[rng.Intn(len(peers))]
}

// escrowResolver is the configured EscrowResolver, else the holder record
// (fed by holders' signed acceptances), else nil.
func (r *Runtime) escrowResolver() EscrowCIDResolver {
	if r.cfg.EscrowResolver != nil {
		return r.cfg.EscrowResolver
	}
	if h := r.holderRecord(); h != nil {
		return h
	}
	return nil
}

// holderRecord returns the holder record startProofOfStorage made, or nil.
func (r *Runtime) holderRecord() *blobHolders {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blobHolders
}
