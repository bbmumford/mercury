// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	mrand "math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/bbmumford/diststore/onchain"
	"github.com/bbmumford/diststore/resolve"
	plutus "github.com/bbmumford/plutus"
	"github.com/bbmumford/plutus/canonical"
	"github.com/bbmumford/swarm"
)

func pinAcceptance(t *testing.T, priv ed25519.PrivateKey, cid string) []byte {
	t.Helper()
	acc := onchain.PinAcceptance{RequestID: "req-1", CID: cid, ReplicatorID: "r", EscrowChain: "ethereum",
		EscrowAddress: "0xE", AcceptedAtUnixMs: time.Now().UnixMilli()}
	if err := acc.Sign(priv); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(&acc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func key(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// A pin acceptance its replicator signed records the node it arrived from as
// the blob's holder; one whose signature fails, and this node's own, record
// nothing.
func TestAVerifiedPinAcceptanceRecordsItsHolder(t *testing.T) {
	selfPub, selfPriv := key(t)
	_, holderPriv := key(t)
	h := newBlobHolders(selfPub)
	h.OnBroadcast(onchain.TopicPinAccept, "holder-1", pinAcceptance(t, holderPriv, "bafy-1"))
	forged := pinAcceptance(t, holderPriv, "bafy-2")
	var acc onchain.PinAcceptance
	if err := json.Unmarshal(forged, &acc); err != nil {
		t.Fatal(err)
	}
	acc.EscrowAddress = "0xATTACKER"
	forged, _ = json.Marshal(&acc)
	h.OnBroadcast(onchain.TopicPinAccept, "holder-1", forged)
	h.OnBroadcast(onchain.TopicPinAccept, "self", pinAcceptance(t, selfPriv, "bafy-3"))
	if got := h.cids(); !reflect.DeepEqual(got, []string{"bafy-1"}) {
		t.Fatalf("recorded CIDs %v, want [bafy-1]", got)
	}
	if got := h.holders("bafy-1"); !reflect.DeepEqual(got, []string{"holder-1"}) {
		t.Fatalf("holders of bafy-1 %v, want [holder-1]", got)
	}
}

// The record is bounded per blob.
func TestTheHolderRecordIsBounded(t *testing.T) {
	h := newBlobHolders(nil)
	for i := 0; i < maxHoldersPerCID; i++ {
		if !h.record("bafy-1", fmt.Sprintf("holder-%d", i), heldEscrow{}) {
			t.Fatalf("holder %d refused below the bound", i)
		}
	}
	if h.record("bafy-1", "one-more", heldEscrow{}) || len(h.holders("bafy-1")) != maxHoldersPerCID {
		t.Fatalf("the record grew past %d holders", maxHoldersPerCID)
	}
}

// The challenger's target is a holder a pin acceptance named on the node: the
// subscription the runtime makes records it, and pickTargetPeer returns it.
// Stop releases the subscription.
func TestTheChallengerTargetsARecordedHolder(t *testing.T) {
	n := newFakeNode()
	r := &Runtime{cfg: Config{Node: n}}
	h := newBlobHolders(nil)
	if err := r.subscribe(onchain.TopicPinAccept, h); err != nil {
		t.Fatal(err)
	}
	r.blobHolders = h
	_, holderPriv := key(t)
	n.Deliver(swarm.Record{Topic: onchain.TopicPinAccept, NodeID: "holder-1", Body: pinAcceptance(t, holderPriv, "bafy-1"), Broadcast: true})
	if got := r.pickTargetPeer("bafy-1", mrand.New(mrand.NewSource(1))); got != "holder-1" {
		t.Fatalf("pickTargetPeer = %q, want holder-1", got)
	}
	if got := r.pickTargetPeer("bafy-unheld", mrand.New(mrand.NewSource(1))); got != "" {
		t.Fatalf("pickTargetPeer for an unheld blob = %q, want none", got)
	}
	if err := r.Stop(); err != nil {
		t.Fatal(err)
	}
	if subs := n.Subscribers(onchain.TopicPinAccept); subs != 0 {
		t.Fatalf("the pin-acceptance topic has %d subscribers after Stop, want 0", subs)
	}
}

// The resolver's query answers from this node's own handler without asking
// the tree: a swarm request never reaches the node that sends it.
func TestTreeQueryAnswersFromThisNodesOwnHandlerFirst(t *testing.T) {
	n := newFakeNode()
	r := &Runtime{cfg: Config{Node: n}}
	if err := r.serveRequests(resolve.TopicBlobFind, &echoResponder{}); err != nil {
		t.Fatal(err)
	}
	q := treeQuery{node: n, local: r.localHandler}
	got, err := q.Query(context.Background(), resolve.TopicBlobFind, []byte("find"))
	if err != nil || len(got) != 1 || string(got[0]) != "re:find" {
		t.Fatalf("Query = %q, %v; want this node's own answer", got, err)
	}
	if len(n.asked) != 0 {
		t.Fatalf("the tree was asked %d times although this node answered", len(n.asked))
	}
	r.stopServing()
	if r.localHandler(resolve.TopicBlobFind) != nil {
		t.Fatal("the local handler outlived stopServing")
	}
}

// A local handler with no answer leaves the question to the tree.
func TestTreeQueryAsksTheTreeWhenThisNodeHasNoAnswer(t *testing.T) {
	n := newFakeNode()
	n.peers["a"] = func(context.Context, swarm.Request) ([]byte, error) { return []byte("A"), nil }
	q := treeQuery{node: n, local: func(string) topicResponder { return silentResponder{} }}
	got, err := q.Query(context.Background(), resolve.TopicBlobFind, []byte("find"))
	if err != nil || len(got) != 1 || string(got[0]) != "A" || len(n.asked) != 1 {
		t.Fatalf("Query = %q, %v after %d tree requests; want the tree's answer", got, err, len(n.asked))
	}
}

type silentResponder struct{}

func (silentResponder) OnMessage(context.Context, string, string, []byte) ([]byte, error) {
	return nil, nil
}

// Stop releases the plutus SDK's subscriptions on the host node, whether or
// not the runtime started, and a runtime built again on the node holds the
// only ones.
func TestStopReleasesThePlutusSubscriptions(t *testing.T) {
	n := newFakeNode()
	probe := swarm.Topic(canonical.WitnessTopic())
	for round := 0; round < 2; round++ {
		p, err := plutus.New(plutus.Config{Node: n})
		if err != nil {
			t.Fatal(err)
		}
		r := &Runtime{cfg: Config{Node: n}, plutus: p}
		if subs := n.Subscribers(probe); subs != 1 {
			t.Fatalf("round %d: %s has %d subscribers, want 1", round, probe, subs)
		}
		if err := r.Stop(); err != nil {
			t.Fatal(err)
		}
		if subs := n.Subscribers(probe); subs != 0 {
			t.Fatalf("round %d: %s has %d subscribers after Stop, want 0", round, probe, subs)
		}
	}
}

// Starting the storage roles subscribes the pin-acceptance topic for the
// holder record and makes the find topic's local answer the resolver asks
// first; Stop releases the subscription and the handlers.
func TestStartWiresTheHolderRecordAndTheLocalResolver(t *testing.T) {
	cfg := minimalConfig(t.TempDir())
	// The store's budget is a share of the host disk minus what the disk
	// already holds; at minimalConfig's 60% a host disk fuller than that
	// leaves no budget for the one small blob this test stores.
	cfg.StorageMaxPct, cfg.StorageTargetHeadroomPct = 100, 0
	n := cfg.Node.(*fakeNode)
	rt, err := NewRuntime(cfg)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if rt.holderRecord() == nil || n.Subscribers(onchain.TopicPinAccept) != 1 {
		t.Fatalf("holder record %v, %d pin-acceptance subscribers; want the record subscribed once",
			rt.holderRecord() != nil, n.Subscribers(onchain.TopicPinAccept))
	}
	if rt.localHandler(resolve.TopicBlobFind) == nil {
		t.Fatal("the find topic has no local answer for the resolver")
	}
	cid, err := rt.blobStore.Put(ctx, []byte("held here"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	found, err := rt.blobResolver.Find(ctx, cid)
	if err != nil || len(found) != 1 {
		t.Fatalf("Find of a blob this node holds = %+v, %v; want this node's own answer", found, err)
	}
	if err := rt.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if subs := n.Subscribers(onchain.TopicPinAccept); subs != 0 {
		t.Fatalf("%d pin-acceptance subscribers after Stop, want 0", subs)
	}
	if rt.localHandler(resolve.TopicBlobFind) != nil {
		t.Fatal("the find topic's local answer outlived Stop")
	}
}
