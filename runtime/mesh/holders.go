// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"bytes"
	"crypto/ed25519"
	"sort"
	"strings"
	"sync"

	"github.com/bbmumford/diststore/onchain"
)

// The holder record is bounded: acceptances arrive from any node the host's
// gate admits, and each one adds a CID or a holder.
const (
	maxHeldCIDs      = 1 << 16
	maxHoldersPerCID = 32
)

// blobHolders records which nodes hold which blobs, so the storage challenger
// has a holder to ask. A holder is written when its pin acceptance reaches
// this node on onchain.TopicPinAccept: the acceptance must carry a valid
// signature by the replicator's identity key (PinAcceptance.Verify), and the
// holder recorded is the swarm NodeID the acceptance arrived from, which
// swarm bound to the record's signing key, so a challenge addressed to it
// (challengeTransport.Ask) reaches the node that accepted the pin.
type blobHolders struct {
	// self is this node's identity key: its own acceptances name no node to
	// challenge.
	self ed25519.PublicKey

	mu    sync.RWMutex
	byCID map[string]map[string]heldEscrow
}

func newBlobHolders(self ed25519.PublicKey) *blobHolders {
	return &blobHolders{self: self, byCID: make(map[string]map[string]heldEscrow)}
}

// OnBroadcast implements swarmtopic.Receiver for onchain.TopicPinAccept. An
// acceptance that does not decode, is not signed by its replicator, names no
// CID or is this node's own is dropped.
func (h *blobHolders) OnBroadcast(_ string, from string, payload []byte) {
	acc, err := onchain.DecodePinAcceptance(payload)
	if err != nil || acc.Verify() != nil {
		return
	}
	if acc.CID == "" || from == "" || bytes.Equal(acc.ReplicatorPub, h.self) {
		return
	}
	h.record(acc.CID, from, heldEscrow{chain: acc.EscrowChain, address: acc.EscrowAddress})
}

// heldEscrow is the escrow a holder's acceptance named for a CID.
type heldEscrow struct {
	chain   string
	address string
}

// record notes holder as holding cid under escrow e (a later acceptance
// from the same holder replaces e). It reports false when the record is
// full: a new CID beyond maxHeldCIDs, or a new holder beyond
// maxHoldersPerCID, is not recorded.
func (h *blobHolders) record(cid, holder string, e heldEscrow) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.byCID[cid]
	if !ok {
		if len(h.byCID) >= maxHeldCIDs {
			return false
		}
		set = make(map[string]heldEscrow)
		h.byCID[cid] = set
	}
	if _, held := set[holder]; held {
		set[holder] = e
		return true
	}
	if len(set) >= maxHoldersPerCID {
		return false
	}
	set[holder] = e
	return true
}

// holders returns the nodes recorded as holding cid, in order.
func (h *blobHolders) holders(cid string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.byCID[cid]))
	for id := range h.byCID[cid] {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// cids returns every CID with a recorded holder, in order.
func (h *blobHolders) cids() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.byCID))
	for cid := range h.byCID {
		out = append(out, cid)
	}
	sort.Strings(out)
	return out
}

// holderCount returns how many distinct nodes hold any recorded blob.
func (h *blobHolders) holderCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[string]struct{})
	for _, set := range h.byCID {
		for id := range set {
			seen[id] = struct{}{}
		}
	}
	return len(seen)
}

// EscrowAddressFor implements EscrowCIDResolver from the acceptances
// recorded: the escrow holder bonded for cid.
func (h *blobHolders) EscrowAddressFor(cid, holder string) (string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	e, ok := h.byCID[cid][holder]
	return e.address, ok && e.address != ""
}

// chainOfEscrow is the chain a recorded acceptance names for escrow address.
func (h *blobHolders) chainOfEscrow(address string) (string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, set := range h.byCID {
		for _, e := range set {
			if e.chain != "" && strings.EqualFold(e.address, address) {
				return e.chain, true
			}
		}
	}
	return "", false
}
