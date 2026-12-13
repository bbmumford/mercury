// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/bbmumford/diststore/onchain"
	"github.com/bbmumford/mercury/store"
	plutus "github.com/bbmumford/plutus"
	"github.com/bbmumford/plutus/reputation"
	"github.com/bbmumford/swarm"
)

type nopFactory struct{}

func (nopFactory) AuthoriseFactory(context.Context, *big.Int) (string, error) { return "", nil }
func (nopFactory) CreateEscrow(context.Context, onchain.CreateEscrowParams) (string, error) {
	return "", errors.New("unused")
}

func pinningRuntime(t *testing.T, pinning PinningConfig) (*Runtime, *fakeNode) {
	t.Helper()
	n := newFakeNode()
	p, err := plutus.New(plutus.Config{Node: n})
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{cfg: Config{Node: n, Pinning: pinning}, plutus: p, status: newStatusTracker()}
	t.Cleanup(func() { _ = r.Stop() })
	return r, n
}

// TestPinningSubscribesEachSideOnlyWhenConfigured: a factory makes this node
// a seller (it hears offers); an enabled policy makes it a replicator (it
// hears requests and awards) and refuses to start without the escrow
// client, the verifier and the blob store it bonds and holds with.
func TestPinningSubscribesEachSideOnlyWhenConfigured(t *testing.T) {
	r, n := pinningRuntime(t, PinningConfig{Factories: map[string]onchain.EscrowFactory{"polygon": nopFactory{}}})
	if err := r.startPinning(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n.Subscribers(swarm.Topic(onchain.TopicPinOffer)) != 1 || r.pinner == nil {
		t.Fatal("a seller with a factory does not hear offers")
	}
	for _, topic := range []string{onchain.TopicPinRequest, onchain.TopicPinAward} {
		if n.Subscribers(swarm.Topic(topic)) != 0 {
			t.Fatalf("a node with replicating off subscribed %s", topic)
		}
	}
	r2, _ := pinningRuntime(t, PinningConfig{Policy: onchain.PinPolicyConfig{Enabled: true}})
	err := r2.startPinning(context.Background())
	if err == nil || !strings.Contains(err.Error(), "EscrowClient") {
		t.Fatalf("an enabled replicator with nothing to bond with started: %v", err)
	}
	r3, _ := pinningRuntime(t, PinningConfig{Policy: onchain.PinPolicyConfig{Enabled: true}})
	r3.cfg.EscrowClient = &fakeEscrowClient{}
	if err := r3.startPinning(context.Background()); err == nil {
		t.Fatal("an enabled replicator with no escrow verifier started")
	}
}

// TestPinMessagesGoOutAsBroadcastsAndOffersReachTheirRequest: the adapter
// broadcasts on the given topic; an offer reaches only the handler for the
// request it names.
func TestPinMessagesGoOutAsBroadcastsAndOffersReachTheirRequest(t *testing.T) {
	n := newFakeNode()
	if err := (nodePublisher{node: n}).Publish(onchain.TopicPinRequest, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	sent := n.Sent()
	if len(sent) != 1 || string(sent[0].Topic) != onchain.TopicPinRequest || !sent[0].Broadcast {
		t.Fatalf("sent %+v", sent)
	}
	router := &offerRouter{handlers: make(map[string]func(onchain.PinOffer))}
	var got []string
	router.SubscribeOffers("req-1", func(o onchain.PinOffer) { got = append(got, o.PayoutAddress) })
	for _, id := range []string{"req-1", "req-2"} {
		router.OnBroadcast(onchain.TopicPinOffer, "peer", []byte(`{"requestId":"`+id+`","payoutAddress":"`+id+`"}`))
	}
	router.UnsubscribeOffers("req-1")
	router.OnBroadcast(onchain.TopicPinOffer, "peer", []byte(`{"requestId":"req-1","payoutAddress":"late"}`))
	if strings.Join(got, ",") != "req-1" {
		t.Fatalf("handler got %v, want only req-1's offer", got)
	}
}

// TestPinListingNeedsAFactoryAndADigitalGood: with no factory PinListing is
// ErrPinningOff; a listing that is not a digital good with content is
// refused before anything is requested.
func TestPinListingNeedsAFactoryAndADigitalGood(t *testing.T) {
	if _, err := (&Runtime{}).PinListing(context.Background(), &store.Listing{Digital: true, DigitalCID: "bafy"}); !errors.Is(err, ErrPinningOff) {
		t.Fatalf("no factory: %v", err)
	}
	r, n := pinningRuntime(t, PinningConfig{Factories: map[string]onchain.EscrowFactory{"polygon": nopFactory{}}})
	if err := r.startPinning(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, l := range []*store.Listing{nil, {Digital: false, DigitalCID: "bafy"}, {Digital: true}} {
		if _, err := r.PinListing(context.Background(), l); err == nil {
			t.Fatalf("listing %+v was pinned", l)
		}
	}
	for _, s := range n.Sent() {
		if string(s.Topic) == onchain.TopicPinRequest {
			t.Fatal("a request went out for a listing that cannot be pinned")
		}
	}
}

// TestASellersReputationComesFromTheReputationService: an unknown seller has
// none; one with a counterparty's signed trade record has its positive rate.
func TestASellersReputationComesFromTheReputationService(t *testing.T) {
	r, _ := pinningRuntime(t, PinningConfig{})
	sellerPub, _ := key(t)
	if rep, known := r.sellerReputation(sellerPub); known || rep != 0 {
		t.Fatalf("unknown seller: %v, %t", rep, known)
	}
	buyerPub, buyer := key(t)
	rec := reputation.ReputationRecord{SubjectPubKey: sellerPub, RecorderPubKey: buyerPub, Type: reputation.RepType(0), Score: 1,
		AppID: "mercury", TxHash: "0xtrade", Timestamp: time.Now()}
	if err := reputation.SignRecord(&rec, buyer); err != nil {
		t.Fatal(err)
	}
	if err := r.plutus.ReputationService.Record(rec); err != nil {
		t.Fatal(err)
	}
	if rep, known := r.sellerReputation(sellerPub); !known || rep != 1 {
		t.Fatalf("seller with one positive trade: %v, %t", rep, known)
	}
	if _, known := (&Runtime{}).sellerReputation(sellerPub); known {
		t.Fatal("a runtime without plutus knew a reputation")
	}
}
