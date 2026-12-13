/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"testing"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
)

func TestMediaCID(t *testing.T) {
	data := []byte("hello media content")
	cid := MediaCID(data)
	if len(cid) != 64 { // SHA-256 hex = 64 chars
		t.Fatalf("expected 64-char CID, got %d", len(cid))
	}

	// Same data should produce same CID.
	cid2 := MediaCID(data)
	if cid != cid2 {
		t.Fatal("CID should be deterministic")
	}

	// Different data should produce different CID.
	cid3 := MediaCID([]byte("different"))
	if cid == cid3 {
		t.Fatal("different data should produce different CID")
	}
}

// --- M5: Replication Tests ---

func TestReplicationPinAndServe(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)

	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	if err := sm.AddListing(testListing("item-2")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	rm := NewReplicationManager(sm, engine)
	if err := rm.RegisterTopics(); err != nil {
		t.Fatalf("register topics: %v", err)
	}

	// Publish a root.
	root, err := sm.Publish()
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	// Set up a second replicator to pin this store.
	repPub, repPriv := generateKeypair(t)
	rm.SetReplicatorIdentity(repPub, repPriv)
	rm.SetCapacity(1000)

	if err := rm.Replicate(t.Context(), *root); err != nil {
		t.Fatalf("replicate: %v", err)
	}

	storeID := sm.StoreID()
	if !rm.IsPinned(storeID) {
		t.Fatal("store should be pinned")
	}
	if rm.PinnedVersion(storeID) != root.Version {
		t.Fatalf("pinned version mismatch")
	}
}

func TestReplicationRefuseStaleVersion(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("a")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	rm := NewReplicationManager(sm, engine)
	if err := rm.RegisterTopics(); err != nil {
		t.Fatalf("rm.RegisterTopics: %v", err)
	}

	root1, _ := sm.Publish()
	if err := sm.AddListing(testListing("b")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	root2, _ := sm.Publish()

	// Pin version 2.
	if err := rm.Replicate(t.Context(), *root2); err != nil {
		t.Fatalf("rm.Replicate: %v", err)
	}

	// Try to replicate version 1 (stale).
	err := rm.Replicate(t.Context(), *root1)
	if err != ErrStaleVersion {
		t.Fatalf("expected ErrStaleVersion, got %v", err)
	}
}

func TestReplicationUnpin(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("a")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	rm := NewReplicationManager(sm, engine)
	if err := rm.RegisterTopics(); err != nil {
		t.Fatalf("rm.RegisterTopics: %v", err)
	}

	root, _ := sm.Publish()
	if err := rm.Replicate(t.Context(), *root); err != nil {
		t.Fatalf("rm.Replicate: %v", err)
	}

	storeID := sm.StoreID()
	if err := rm.Unpin(storeID); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if rm.IsPinned(storeID) {
		t.Fatal("store should not be pinned after unpin")
	}
}

func TestReplicationServeLocal(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)

	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	if _, err := sm.Publish(); err != nil {
		t.Fatalf("sm.Publish: %v", err)
	}

	rm := NewReplicationManager(sm, engine)

	resp, err := rm.ServeStore(t.Context(), "buyer-1", StoreRequest{
		StoreID:   sm.StoreID(),
		ListingID: "item-1",
		Nonce:     []byte("nonce-123"),
	})
	if err != nil {
		t.Fatalf("serve store: %v", err)
	}
	if resp == nil || len(resp.Payload) == 0 {
		t.Fatal("response payload is empty")
	}
	if len(resp.MerkleProof) == 0 {
		t.Fatal("response merkle proof is empty")
	}

	// Verify the content hash matches the payload.
	expectedHash := HashMedia(resp.Payload)
	if resp.ContentHash != expectedHash {
		t.Fatal("content hash mismatch")
	}
}

func TestReplicationServePinned(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)

	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	rm := NewReplicationManager(sm, engine)
	if err := rm.RegisterTopics(); err != nil {
		t.Fatalf("rm.RegisterTopics: %v", err)
	}

	root, _ := sm.Publish()
	if err := rm.Replicate(t.Context(), *root); err != nil {
		t.Fatalf("rm.Replicate: %v", err)
	}

	// Set pinned listings data.
	storeID := sm.StoreID()
	if err := rm.SetPinnedListings(storeID, []*Listing{testListing("item-1")}); err != nil {
		t.Fatalf("rm.SetPinnedListings: %v", err)
	}

	resp, err := rm.ServeStore(t.Context(), "buyer-2", StoreRequest{
		StoreID:   storeID,
		ListingID: "item-1",
	})
	if err != nil {
		t.Fatalf("serve pinned: %v", err)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("empty payload from pinned store")
	}
}

func TestPinAnnouncementSignVerify(t *testing.T) {
	pub, priv := generateKeypair(t)

	pa := &PinAnnouncement{
		ReplicatorPubKey: pub,
		StoreID:          "store-abc",
		StoreVersion:     5,
		CapacityMB:       1000,
	}

	if err := SignPinAnnouncement(pa, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if !VerifyPinAnnouncement(pa) {
		t.Fatal("valid pin announcement failed verification")
	}

	// Tamper.
	pa.StoreVersion = 999
	if VerifyPinAnnouncement(pa) {
		t.Fatal("tampered announcement should fail verification")
	}
}

func TestStoreAdSignVerify(t *testing.T) {
	pub, priv := generateKeypair(t)

	ad := &StoreAd{
		OwnerPubKey:  pub,
		Name:         "My Store",
		Categories:   []string{"electronics"},
		Version:      3,
		ListingCount: 10,
		MerkleRoot:   []byte{1, 2, 3},
	}

	if err := SignStoreAd(ad, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if !VerifyStoreAd(ad) {
		t.Fatal("valid store ad failed verification")
	}

	ad.Name = "Tampered"
	if VerifyStoreAd(ad) {
		t.Fatal("tampered ad should fail verification")
	}
}

func TestMultipleReplicatorsSameStore(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("a")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	root, _ := sm.Publish()

	// Create two replicators.
	rm1 := NewReplicationManager(sm, engine)
	if err := rm1.RegisterTopics(); err != nil {
		t.Fatalf("rm1.RegisterTopics: %v", err)
	}

	// rm2 shares the engine but has its own pinned state.
	rm2 := &ReplicationManager{
		store:  sm,
		node:   engine,
		peers:  make(map[string]time.Time),
		pinned: make(map[string]*pinnedStore),
	}

	if err := rm1.Replicate(t.Context(), *root); err != nil {
		t.Fatalf("rm1.Replicate: %v", err)
	}
	if err := rm2.Replicate(t.Context(), *root); err != nil {
		t.Fatalf("rm2.Replicate: %v", err)
	}

	storeID := sm.StoreID()
	if !rm1.IsPinned(storeID) {
		t.Fatal("rm1 should have store pinned")
	}
	if !rm2.IsPinned(storeID) {
		t.Fatal("rm2 should have store pinned")
	}
}

func TestPeerCountTracking(t *testing.T) {
	engine := swarmtopic.NewLoopback("self")
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("a")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	if _, err := sm.Publish(); err != nil {
		t.Fatalf("sm.Publish: %v", err)
	}

	rm := NewReplicationManager(sm, engine)

	if _, err := rm.ServeStore(t.Context(), "peer-1", StoreRequest{StoreID: sm.StoreID()}); err != nil {
		t.Fatalf("rm.ServeStore: %v", err)
	}
	if _, err := rm.ServeStore(t.Context(), "peer-2", StoreRequest{StoreID: sm.StoreID()}); err != nil {
		t.Fatalf("rm.ServeStore: %v", err)
	}
	if _, err := rm.ServeStore(t.Context(), "peer-1", StoreRequest{StoreID: sm.StoreID()}); err != nil {
		t.Fatalf("rm.ServeStore: %v", err)
	} // duplicate

	if rm.PeerCount() != 2 {
		t.Fatalf("expected 2 peers, got %d", rm.PeerCount())
	}
}
