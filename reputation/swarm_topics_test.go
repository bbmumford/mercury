/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package reputation

import (
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// Submit publishes the review into its (seller, reviewer, order) slot on
// mercury.reviews, so a reviewer's newer version replaces the older one on
// every peer.
func TestSubmitPublishesIntoTheReviewsSlot(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	rs := NewReviewService(n)
	seller := sellerKey(t)
	var r Review
	if err := json.Unmarshal(signedReview(t, seller, "order-1", 5, time.Now()), &r); err != nil {
		t.Fatal(err)
	}
	if err := rs.Submit(r); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	want := reviewKey(hex.EncodeToString(r.SellerPubKey), hex.EncodeToString(r.ReviewerPubKey), r.OrderID)
	sent := n.Sent()
	if len(sent) != 1 || sent[0].Topic != swarm.Topic(topicReviews) || sent[0].Broadcast || sent[0].Key != want {
		t.Fatalf("sent %+v, want one keyed publish on %s under %s", sent, topicReviews, want)
	}
}
