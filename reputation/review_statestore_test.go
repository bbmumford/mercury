/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package reputation

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// signedReview returns a review of seller signed by a fresh reviewer key,
// stamped by its author at at, and its wire form.
func signedReview(t *testing.T, seller ed25519.PublicKey, order string, rating int, at time.Time) []byte {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	r := Review{ReviewerPubKey: pub, SellerPubKey: seller, OrderID: order, Rating: rating, Title: "t", Timestamp: at}
	if err := r.Sign(priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}

func sellerKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// reviewFromPeer hands data to the service the way the node does: a record
// on the review topic, which every review a peer sends, replays or repairs
// arrives as.
func reviewFromPeer(n *swarmtopic.Loopback, data []byte) {
	n.Deliver(swarm.Record{Topic: topicReviews, NodeID: "peer", Key: "k", Body: data})
}

// A peer's review is admitted only under the rule Submit applies: a signed
// review with a rating outside 1-5 is refused.
func TestAPeersReviewIsRefusedWhereSubmitRefusesIt(t *testing.T) {
	seller := sellerKey(t)
	n := swarmtopic.NewLoopback("self")
	rs := NewReviewService(n)
	defer rs.Close()
	reviewFromPeer(n, signedReview(t, seller, "order-bad", 9, time.Now().UTC()))
	if rs.ReviewCount(seller) != 0 {
		t.Fatalf("a refused review reached the service (%d held)", rs.ReviewCount(seller))
	}
}

// One review per reviewer per order: a later second review of the same order
// by the same reviewer leaves the held one in place.
func TestOneReviewPerReviewerPerOrder(t *testing.T) {
	seller := sellerKey(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).UTC()
	mk := func(rating int, when time.Time) []byte {
		r := Review{ReviewerPubKey: pub, SellerPubKey: seller, OrderID: "order-1", Rating: rating, Timestamp: when}
		if err := r.Sign(priv); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(r)
		return b
	}
	n := swarmtopic.NewLoopback("self")
	rs := NewReviewService(n)
	defer rs.Close()
	reviewFromPeer(n, mk(5, at))
	reviewFromPeer(n, mk(1, at.Add(time.Minute)))
	held := rs.ForSeller(seller)
	if len(held) != 1 || held[0].Rating != 5 {
		t.Fatalf("held %+v, want the first review alone", held)
	}
}

// Close releases the review subscription: nothing reaches the service from
// the node, and a service built again on the same node is the topic's only
// subscriber.
func TestCloseReleasesTheReviewSubscription(t *testing.T) {
	seller := sellerKey(t)
	n := swarmtopic.NewLoopback("self")
	rs := NewReviewService(n)
	rs.Close()
	reviewFromPeer(n, signedReview(t, seller, "order-late", 4, time.Now().UTC()))
	if rs.ReviewCount(seller) != 0 {
		t.Fatalf("a closed service holds %d reviews", rs.ReviewCount(seller))
	}
	again := NewReviewService(n)
	defer again.Close()
	if subs := n.Subscribers(topicReviews); subs != 1 {
		t.Fatalf("the review topic has %d subscribers after a rebuild, want 1", subs)
	}
}
