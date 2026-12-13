/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package profile

import (
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// signedProfile returns a profile signed by a fresh key, stamped by its
// author at updatedAt, and its wire form.
func signedProfile(t *testing.T, name string, updatedAt time.Time) (UserProfile, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	p := UserProfile{
		PubKey:    pub,
		Name:      name,
		JoinedAt:  updatedAt.Add(-time.Hour),
		UpdatedAt: updatedAt,
	}
	if err := p.Sign(priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return p, data
}

// fromPeer hands data to ps the way the node does: a record on the profile
// topic, which every profile a peer sends, replays or repairs arrives as.
func fromPeer(n *swarmtopic.Loopback, data []byte) {
	n.Deliver(swarm.Record{Topic: topicProfiles, NodeID: "peer", Key: "k", Body: data})
}

// A peer's profile is admitted only under the rule Set applies: a signed
// profile whose bio is over the limit is refused.
func TestAPeersProfileIsRefusedWhereSetRefusesIt(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := UserProfile{PubKey: pub, Name: "long", Bio: strings.Repeat("b", maxBioLength+1), JoinedAt: now, UpdatedAt: now}
	if err := p.Sign(priv); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(p)

	n := swarmtopic.NewLoopback("self")
	ps := NewProfileService(n)
	defer ps.Close()
	if err := ps.mergeProfile(&p); err == nil {
		t.Fatal("mergeProfile admitted a signed profile whose bio is over the limit Set enforces")
	}
	fromPeer(n, data)
	if ps.CachedProfiles() != 0 {
		t.Fatalf("a refused profile reached the cache (%d held)", ps.CachedProfiles())
	}
}

// The newer profile of the same author replaces the older one, and an older
// copy arriving afterwards changes nothing.
func TestANewerProfileReplacesTheHeldOne(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).UTC()
	mk := func(name string, when time.Time) []byte {
		p := UserProfile{PubKey: pub, Name: name, JoinedAt: at, UpdatedAt: when}
		if err := p.Sign(priv); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(p)
		return b
	}
	older, newer := mk("old", at), mk("new", at.Add(time.Minute))

	n := swarmtopic.NewLoopback("self")
	ps := NewProfileService(n)
	defer ps.Close()
	fromPeer(n, older)
	fromPeer(n, newer)
	fromPeer(n, older)
	got, err := ps.Get(pub)
	if err != nil || got == nil || got.Name != "new" || ps.CachedProfiles() != 1 {
		t.Fatalf("held %+v (err %v, %d cached), want the newer profile alone", got, err, ps.CachedProfiles())
	}
}

// Close releases the profile subscription: nothing reaches the service from
// the node, and a service built again on the same node is the topic's only
// subscriber.
func TestCloseReleasesTheProfileSubscription(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	ps := NewProfileService(n)
	ps.Close()
	_, data := signedProfile(t, "late", time.Now().UTC())
	fromPeer(n, data)
	if ps.CachedProfiles() != 0 {
		t.Fatalf("a closed service cached %d profiles", ps.CachedProfiles())
	}
	again := NewProfileService(n)
	defer again.Close()
	if subs := n.Subscribers(topicProfiles); subs != 1 {
		t.Fatalf("the profile topic has %d subscribers after a rebuild, want 1", subs)
	}
}
