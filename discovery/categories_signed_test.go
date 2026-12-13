/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package discovery

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/mercury/store"
	"github.com/bbmumford/swarm"
)

func ownerKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func listingOf(pub ed25519.PublicKey, id string) store.Listing {
	return store.Listing{ID: id, StoreID: store.StoreID(pub), Title: "Book", Price: 100, Currency: "AUD", SellerID: "seller"}
}

// signedAnnouncement is the announcement priv signs for listing id of the
// store storeID on category.
func signedAnnouncement(pub ed25519.PublicKey, priv ed25519.PrivateKey, storeID, id, category string) CategoryAnnouncement {
	a := CategoryAnnouncement{StoreID: storeID, ListingID: id, Title: "Book", Price: 100, Currency: "AUD",
		Category: category, SellerID: "seller", PublishedAt: time.Now().Unix(), OwnerPubKey: append([]byte(nil), pub...)}
	a.Signature = ed25519.Sign(priv, announcementSigningBytes(&a))
	return a
}

func listed(cm *CategoryManager, category, id string) bool {
	for _, l := range cm.Browse(category) {
		if l.ID == id {
			return true
		}
	}
	return false
}

// PublishListing signs the announcement with the store's key, so it is
// stored where it arrives (here, this node's own subscriber); a key that is
// not the store's is refused and nothing is sent.
func TestPublishListingSignsWithTheStoresKey(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	cm := NewCategoryManager(n)
	defer cm.Close()
	if err := cm.Subscribe("books"); err != nil {
		t.Fatal(err)
	}
	pub, priv := ownerKey(t)
	_, otherPriv := ownerKey(t)
	if err := cm.PublishListing("books", listingOf(pub, "l-other"), otherPriv); !errors.Is(err, ErrNotTheStoreOwner) {
		t.Fatalf("PublishListing with another store's key = %v, want ErrNotTheStoreOwner", err)
	}
	if sent := n.Sent(); len(sent) != 0 {
		t.Fatalf("a refused listing sent %d messages", len(sent))
	}
	if err := cm.PublishListing("books", listingOf(pub, "l1"), priv); err != nil {
		t.Fatal(err)
	}
	sent := n.Sent()
	if len(sent) != 1 {
		t.Fatalf("PublishListing sent %d messages, want 1", len(sent))
	}
	var a CategoryAnnouncement
	if err := json.Unmarshal(sent[0].Body, &a); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.OwnerPubKey, pub) || verifyAnnouncement(&a) != nil {
		t.Fatalf("the announcement sent is not signed by the store's key: %+v", a)
	}
	if !listed(cm, "books", "l1") {
		t.Fatal("the signed announcement was not stored")
	}
}

// Only an announcement its store's owner signed, for the category it arrives
// on, is stored: unsigned, signed by a key its StoreID does not name, changed
// after signing, or signed for another category, it is refused.
func TestAnAnnouncementItsStoreDidNotSignIsRefused(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	cm := NewCategoryManager(n)
	defer cm.Close()
	if err := cm.Subscribe("books"); err != nil {
		t.Fatal(err)
	}
	pub, priv := ownerKey(t)
	otherPub, otherPriv := ownerKey(t)
	storeID := store.StoreID(pub)
	unsigned := CategoryAnnouncement{StoreID: storeID, ListingID: "unsigned", Category: "books", PublishedAt: time.Now().Unix()}
	changed := signedAnnouncement(pub, priv, storeID, "changed", "books")
	changed.Price = 1
	for name, a := range map[string]CategoryAnnouncement{
		"unsigned":                    unsigned,
		"another key for this store":  signedAnnouncement(otherPub, otherPriv, storeID, "other-key", "books"),
		"changed after signing":       changed,
		"signed for another category": signedAnnouncement(pub, priv, storeID, "games-only", "games"),
	} {
		body, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		n.Deliver(swarm.Record{Topic: swarm.Topic(topicPrefix + "books"), NodeID: "peer-1", Body: body, Broadcast: true})
		if listed(cm, "books", a.ListingID) {
			t.Fatalf("%s: the announcement was stored", name)
		}
	}
	good := signedAnnouncement(pub, priv, storeID, "good", "books")
	body, err := json.Marshal(good)
	if err != nil {
		t.Fatal(err)
	}
	n.Deliver(swarm.Record{Topic: swarm.Topic(topicPrefix + "books"), NodeID: "peer-1", Body: body, Broadcast: true})
	if !listed(cm, "books", "good") {
		t.Fatal("an announcement its store's owner signed was not stored")
	}
}
