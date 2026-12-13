/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/bbmumford/minerva/crdt"
)

func generateKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}
	return pub, priv
}

func testStoreManager(t *testing.T) *StoreManager {
	t.Helper()
	pub, priv := generateKeypair(t)
	return NewStoreManager(StoreManagerConfig{
		OwnerPubKey:  pub,
		OwnerPrivKey: priv,
		Name:         "Test Store",
		Description:  "A test store",
		Categories:   []string{"electronics", "gadgets"},
		NodeID:       "test-node",
		HLC:          crdt.NewHLC("test-node"),
	})
}

func testListing(id string) *Listing {
	return &Listing{
		ID:          id,
		Title:       "Widget " + id,
		Description: "A fine widget",
		Price:       1999,
		Currency:    "USD",
		Images:      []string{"cid-img-1", "cid-img-2"},
		Variants: []Variant{
			{Name: "Size", Value: "Large", PriceModifier: 200},
		},
		ShippingOpts: []ShippingOption{
			{Name: "Standard", Price: 500, EstDays: 5},
		},
		Digital:    false,
		DigitalCID: "",
	}
}

// --- M4: Store Protocol Tests ---

func TestSignAndVerifyStoreRoot(t *testing.T) {
	pub, priv := generateKeypair(t)

	root := &StoreRoot{
		OwnerPubKey: pub,
		Name:        "Test Store",
		Description: "desc",
		Categories:  []string{"cat1"},
		MerkleRoot:  []byte{1, 2, 3},
		Version:     1,
		Timestamp:   time.Now(),
	}

	if err := SignStoreRoot(root, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if len(root.Signature) == 0 {
		t.Fatal("signature is empty")
	}
	if err := VerifyStoreRoot(root); err != nil {
		t.Fatalf("verify valid: %v", err)
	}
}

func TestVerifyStoreRootTampered(t *testing.T) {
	pub, priv := generateKeypair(t)

	root := &StoreRoot{
		OwnerPubKey: pub,
		Name:        "Test Store",
		MerkleRoot:  []byte{1, 2, 3},
		Version:     1,
		Timestamp:   time.Now(),
	}

	if err := SignStoreRoot(root, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}

	// Tamper with the name.
	root.Name = "Tampered Store"
	if err := VerifyStoreRoot(root); err != ErrInvalidSignature {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}
}

func TestSignStoreRootNilKey(t *testing.T) {
	root := &StoreRoot{OwnerPubKey: make([]byte, 32)}
	if err := SignStoreRoot(root, nil); err != ErrNilPrivateKey {
		t.Fatalf("expected ErrNilPrivateKey, got %v", err)
	}
}

func TestStoreRootProtoRoundTrip(t *testing.T) {
	pub, priv := generateKeypair(t)
	root := &StoreRoot{
		OwnerPubKey: pub,
		Name:        "Proto Test",
		Description: "roundtrip",
		Categories:  []string{"a", "b"},
		MerkleRoot:  []byte{10, 20, 30},
		Version:     42,
		Timestamp:   time.UnixMilli(time.Now().UnixMilli()), // truncate for comparison
	}
	if err := SignStoreRoot(root, priv); err != nil {
		t.Fatalf("SignStoreRoot: %v", err)
	}

	msg := StoreRootToProto(root)
	back := StoreRootFromProto(msg)

	if back.Name != root.Name || back.Version != root.Version {
		t.Fatal("proto roundtrip mismatch")
	}
	if !bytes.Equal(back.OwnerPubKey, root.OwnerPubKey) {
		t.Fatal("pubkey mismatch")
	}
	if !back.Timestamp.Equal(root.Timestamp) {
		t.Fatalf("timestamp mismatch: %v vs %v", back.Timestamp, root.Timestamp)
	}
}

// --- Merkle Tree Tests ---

func TestBuildTreeAndProof(t *testing.T) {
	listings := []*Listing{
		testListing("a"),
		testListing("b"),
		testListing("c"),
	}

	tree, err := BuildTree(listings)
	if err != nil {
		t.Fatalf("build tree: %v", err)
	}

	root := tree.Root()
	if root == [32]byte{} {
		t.Fatal("root is zero")
	}
	if tree.LeafCount() != 3 {
		t.Fatalf("expected 3 leaves, got %d", tree.LeafCount())
	}

	// Generate and verify proof for each listing.
	for _, l := range listings {
		leafHash, err := HashListing(l)
		if err != nil {
			t.Fatalf("hash listing: %v", err)
		}
		proof, err := tree.GenerateProof(leafHash)
		if err != nil {
			t.Fatalf("generate proof for %s: %v", l.ID, err)
		}
		ok, err := VerifyProof(l, proof, root)
		if err != nil {
			t.Fatalf("verify proof: %v", err)
		}
		if !ok {
			t.Fatalf("proof verification failed for listing %s", l.ID)
		}
	}
}

func TestMerkleRootChangesOnUpdate(t *testing.T) {
	listings := []*Listing{
		testListing("a"),
		testListing("b"),
		testListing("c"),
	}

	tree1, _ := BuildTree(listings)
	root1 := tree1.Root()

	// Modify one listing.
	listings[1].Title = "Updated Widget"
	tree2, _ := BuildTree(listings)
	root2 := tree2.Root()

	if root1 == root2 {
		t.Fatal("Merkle root should change when a listing is modified")
	}
}

func TestBuildTreeEmpty(t *testing.T) {
	_, err := BuildTree(nil)
	if err != ErrEmptyTree {
		t.Fatalf("expected ErrEmptyTree, got %v", err)
	}
}

func TestVerifyProofWrongRoot(t *testing.T) {
	listings := []*Listing{testListing("a"), testListing("b")}
	tree, _ := BuildTree(listings)

	leafHash, _ := HashListing(listings[0])
	proof, _ := tree.GenerateProof(leafHash)

	fakeRoot := [32]byte{0xff}
	ok := VerifyProofHash(proof, fakeRoot)
	if ok {
		t.Fatal("proof should fail against wrong root")
	}
}

// --- StoreManager CRUD Tests ---

func TestAddAndGetListing(t *testing.T) {
	sm := testStoreManager(t)
	l := testListing("item-1")

	if err := sm.AddListing(l); err != nil {
		t.Fatalf("add: %v", err)
	}

	got, err := sm.GetListing("item-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != "Widget item-1" {
		t.Fatalf("expected title 'Widget item-1', got %q", got.Title)
	}
	if got.Price != 1999 {
		t.Fatalf("expected price 1999, got %d", got.Price)
	}
	if len(got.Images) != 2 {
		t.Fatalf("expected 2 images, got %d", len(got.Images))
	}
	if len(got.Variants) != 1 {
		t.Fatalf("expected 1 variant, got %d", len(got.Variants))
	}
}

func TestUpdateListing(t *testing.T) {
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	err := sm.UpdateListing(&Listing{
		ID:    "item-1",
		Title: "Updated Widget",
		Price: 2499,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}

	got, _ := sm.GetListing("item-1")
	if got.Title != "Updated Widget" {
		t.Fatalf("title not updated: %q", got.Title)
	}
	if got.Price != 2499 {
		t.Fatalf("price not updated: %d", got.Price)
	}
	// Description should be unchanged.
	if got.Description != "A fine widget" {
		t.Fatalf("description changed unexpectedly: %q", got.Description)
	}
}

func TestRemoveListing(t *testing.T) {
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	if err := sm.RemoveListing("item-1"); err != nil {
		t.Fatalf("remove: %v", err)
	}

	_, err := sm.GetListing("item-1")
	if err != ErrListingNotFound {
		t.Fatalf("expected ErrListingNotFound, got %v", err)
	}

	// Should not appear in AllListings.
	if len(sm.AllListings()) != 0 {
		t.Fatal("deleted listing still appears in AllListings")
	}
}

func TestAllListings(t *testing.T) {
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("a")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	if err := sm.AddListing(testListing("b")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	if err := sm.AddListing(testListing("c")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	all := sm.AllListings()
	if len(all) != 3 {
		t.Fatalf("expected 3 listings, got %d", len(all))
	}
}

func TestRemoveNonexistent(t *testing.T) {
	sm := testStoreManager(t)
	err := sm.RemoveListing("nope")
	if err != ErrListingNotFound {
		t.Fatalf("expected ErrListingNotFound, got %v", err)
	}
}

func TestUpdateDeletedListing(t *testing.T) {
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	if err := sm.RemoveListing("item-1"); err != nil {
		t.Fatalf("sm.RemoveListing: %v", err)
	}

	err := sm.UpdateListing(&Listing{ID: "item-1", Title: "Ghost"})
	if err != ErrListingNotFound {
		t.Fatalf("expected ErrListingNotFound, got %v", err)
	}
}

// --- Publish & Version Tests ---

func TestPublishIncrementsVersion(t *testing.T) {
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("a")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}

	r1, err := sm.Publish()
	if err != nil {
		t.Fatalf("publish 1: %v", err)
	}
	if r1.Version != 1 {
		t.Fatalf("expected version 1, got %d", r1.Version)
	}
	if err := VerifyStoreRoot(r1); err != nil {
		t.Fatalf("verify root 1: %v", err)
	}

	if err := sm.AddListing(testListing("b")); err != nil {
		t.Fatalf("sm.AddListing: %v", err)
	}
	r2, err := sm.Publish()
	if err != nil {
		t.Fatalf("publish 2: %v", err)
	}
	if r2.Version != 2 {
		t.Fatalf("expected version 2, got %d", r2.Version)
	}
	if bytes.Equal(r1.MerkleRoot, r2.MerkleRoot) {
		t.Fatal("merkle roots should differ after adding a listing")
	}
}

func TestPublishEmptyStore(t *testing.T) {
	sm := testStoreManager(t)
	root, err := sm.Publish()
	if err != nil {
		t.Fatalf("publish empty: %v", err)
	}
	if root.MerkleRoot != nil {
		t.Fatal("empty store should have nil merkle root")
	}
	if root.Version != 1 {
		t.Fatalf("expected version 1, got %d", root.Version)
	}
}

// --- Listing Serialization Tests ---

func TestListingMarshalRoundTrip(t *testing.T) {
	l := testListing("rt")
	l.CreatedAt = time.UnixMilli(time.Now().UnixMilli())
	l.UpdatedAt = l.CreatedAt

	data, err := MarshalListing(l)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	back, err := UnmarshalListing(data)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if back.ID != l.ID || back.Title != l.Title || back.Price != l.Price {
		t.Fatal("roundtrip mismatch")
	}
	if len(back.Variants) != len(l.Variants) {
		t.Fatal("variants mismatch")
	}
	if len(back.ShippingOpts) != len(l.ShippingOpts) {
		t.Fatal("shipping opts mismatch")
	}
}

// --- Media CID Tests ---
