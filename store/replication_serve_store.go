/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	pb "github.com/bbmumford/mercury/store/proto"
	"google.golang.org/protobuf/proto"
)

// ServeStore handles a data request for a store. It looks up the requested
// listing or store root from pinned data (or the local store if the requester
// is asking for our own store) and returns the serialized response.
func (r *ReplicationManager) ServeStore(ctx context.Context, requesterID string, req StoreRequest) (*StoreResponse, error) {
	r.mu.Lock()
	r.peers[requesterID] = time.Now()
	r.mu.Unlock()

	storeID := req.StoreID

	// Check if this is our own store.
	if storeID == r.store.StoreID() {
		return r.serveLocal(ctx, req)
	}

	// Check pinned stores.
	r.mu.RLock()
	ps, ok := r.pinned[storeID]
	r.mu.RUnlock()
	if !ok {
		return nil, ErrStoreNotFound
	}

	return r.servePinned(ctx, ps, req)
}

// StoreRequest is a data request for store content.
type StoreRequest struct {
	StoreID   string
	ListingID string
	MediaCID  string
	Nonce     []byte
}

// StoreResponse is the response to a store data request.
type StoreResponse struct {
	Payload     []byte
	MerkleProof []byte
	ContentHash [32]byte
}

func (r *ReplicationManager) serveLocal(ctx context.Context, req StoreRequest) (*StoreResponse, error) {
	if req.ListingID != "" {
		listing, err := r.store.GetListing(req.ListingID)
		if err != nil {
			return nil, err
		}

		data, err := MarshalListing(listing)
		if err != nil {
			return nil, err
		}

		contentHash := HashMedia(data)

		// Build Merkle proof.
		tree, err := r.store.BuildMerkleTree()
		if err != nil {
			return nil, err
		}
		leafHash, err := HashListing(listing)
		if err != nil {
			return nil, err
		}
		proof, err := tree.GenerateProof(leafHash)
		if err != nil {
			return nil, err
		}
		proofBytes, err := marshalProof(proof)
		if err != nil {
			return nil, err
		}

		return &StoreResponse{
			Payload:     data,
			MerkleProof: proofBytes,
			ContentHash: contentHash,
		}, nil
	}

	// Return the StoreRoot.
	root := r.store.LastRoot()
	if root == nil {
		return nil, ErrStoreNotFound
	}
	data, err := proto.Marshal(StoreRootToProto(root))
	if err != nil {
		return nil, err
	}
	return &StoreResponse{
		Payload:     data,
		ContentHash: HashMedia(data),
	}, nil
}

func (r *ReplicationManager) servePinned(ctx context.Context, ps *pinnedStore, req StoreRequest) (*StoreResponse, error) {
	if req.ListingID != "" {
		if ps.listings == nil {
			return nil, ErrListingNotFound
		}
		for _, l := range ps.listings {
			if l.ID == req.ListingID {
				data, err := MarshalListing(l)
				if err != nil {
					return nil, err
				}
				contentHash := HashMedia(data)

				// Build Merkle proof from pinned listings.
				tree, err := BuildTree(ps.listings)
				if err != nil {
					return nil, err
				}
				leafHash, err := HashListing(l)
				if err != nil {
					return nil, err
				}
				proof, err := tree.GenerateProof(leafHash)
				if err != nil {
					return nil, err
				}
				proofBytes, err := marshalProof(proof)
				if err != nil {
					return nil, err
				}

				return &StoreResponse{
					Payload:     data,
					MerkleProof: proofBytes,
					ContentHash: contentHash,
				}, nil
			}
		}
		return nil, ErrListingNotFound
	}

	// Return the pinned StoreRoot.
	data, err := proto.Marshal(StoreRootToProto(ps.root))
	if err != nil {
		return nil, err
	}
	return &StoreResponse{
		Payload:     data,
		ContentHash: HashMedia(data),
	}, nil
}

// PeerCount returns the number of peers that have requested data from us.
func (r *ReplicationManager) PeerCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.peers)
}

// --- gossip subscriber adapters ---

type adSubscriber struct {
	rm *ReplicationManager
}

func (s *adSubscriber) OnBroadcast(topic string, from string, payload []byte) {
	ad, err := unmarshalStoreAd(payload)
	if err != nil {
		return
	}
	if !VerifyStoreAd(ad) {
		return
	}
	s.rm.mu.RLock()
	subs := s.rm.adSubscribers
	s.rm.mu.RUnlock()
	for _, fn := range subs {
		fn(*ad)
	}
}

type pinSubscriber struct {
	rm *ReplicationManager
}

func (s *pinSubscriber) OnBroadcast(topic string, from string, payload []byte) {
	pa, err := unmarshalPinAnnouncement(payload)
	if err != nil {
		return
	}
	if !VerifyPinAnnouncement(pa) {
		return
	}
	s.rm.mu.RLock()
	subs := s.rm.pinSubscribers
	s.rm.mu.RUnlock()
	for _, fn := range subs {
		fn(*pa)
	}
}

// --- serialization helpers ---

// storeAdWire is the JSON envelope for StoreAd serialization.
// Core fields are protobuf-encoded for signing determinism; addresses
// are carried in the JSON envelope so no proto changes are needed.
type storeAdWire struct {
	Core      []byte   `json:"core"`                // protobuf-encoded StoreAdProto
	Addresses []string `json:"addresses,omitempty"` // custom announce addresses
}

func marshalStoreAd(ad *StoreAd) ([]byte, error) {
	msg := &pb.StoreAdProto{
		OwnerPubKey:  ad.OwnerPubKey,
		Name:         ad.Name,
		Categories:   ad.Categories,
		Version:      ad.Version,
		ListingCount: ad.ListingCount,
		MerkleRoot:   ad.MerkleRoot,
		Signature:    ad.Signature,
	}
	core, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}
	wire := storeAdWire{
		Core:      core,
		Addresses: ad.Addresses,
	}
	return json.Marshal(wire)
}

func unmarshalStoreAd(data []byte) (*StoreAd, error) {
	var wire storeAdWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, fmt.Errorf("store: store ad envelope: %w", err)
	}
	if len(wire.Core) == 0 {
		return nil, errors.New("store: store ad envelope carries no core")
	}
	msg := &pb.StoreAdProto{}
	if err := proto.Unmarshal(wire.Core, msg); err != nil {
		return nil, err
	}
	return &StoreAd{
		OwnerPubKey:  msg.OwnerPubKey,
		Name:         msg.Name,
		Categories:   msg.Categories,
		Version:      msg.Version,
		ListingCount: msg.ListingCount,
		MerkleRoot:   msg.MerkleRoot,
		Signature:    msg.Signature,
		Addresses:    wire.Addresses,
	}, nil
}

func marshalPinAnnouncement(pa *PinAnnouncement) ([]byte, error) {
	msg := &pb.PinAnnouncementProto{
		ReplicatorPubKey: pa.ReplicatorPubKey,
		StoreId:          pa.StoreID,
		StoreVersion:     pa.StoreVersion,
		CapacityMb:       pa.CapacityMB,
		Signature:        pa.Signature,
	}
	return proto.Marshal(msg)
}

func unmarshalPinAnnouncement(data []byte) (*PinAnnouncement, error) {
	msg := &pb.PinAnnouncementProto{}
	if err := proto.Unmarshal(data, msg); err != nil {
		return nil, err
	}
	return &PinAnnouncement{
		ReplicatorPubKey: msg.ReplicatorPubKey,
		StoreID:          msg.StoreId,
		StoreVersion:     msg.StoreVersion,
		CapacityMB:       msg.CapacityMb,
		Signature:        msg.Signature,
	}, nil
}

// proofWire is the JSON wire format for Merkle proofs.
type proofWire struct {
	LeafHash [32]byte        `json:"leaf"`
	Path     []proofNodeWire `json:"path"`
}

type proofNodeWire struct {
	Hash    [32]byte `json:"h"`
	IsRight bool     `json:"r"`
}

func marshalProof(p *MerkleProof) ([]byte, error) {
	w := proofWire{LeafHash: p.LeafHash}
	w.Path = make([]proofNodeWire, len(p.Path))
	for i, n := range p.Path {
		w.Path[i] = proofNodeWire(n)
	}
	return json.Marshal(w)
}
