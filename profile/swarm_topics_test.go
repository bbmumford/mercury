/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package profile

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// Set publishes the profile into its author key's slot on mercury.profiles,
// and a service subscribing later is replayed it.
func TestSetPublishesIntoTheAuthorKeysSlot(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	ps := NewProfileService(n)
	p, _ := signedProfile(t, "alice", time.Now())
	if err := ps.Set(p); err != nil {
		t.Fatalf("Set: %v", err)
	}
	sent := n.Sent()
	if len(sent) != 1 || sent[0].Topic != swarm.Topic(topicProfiles) || sent[0].Broadcast || sent[0].Key != hex.EncodeToString(p.PubKey) {
		t.Fatalf("sent %+v, want one keyed publish on %s under the author key", sent, topicProfiles)
	}
	late := NewProfileService(n)
	if got, err := late.Get(p.PubKey); err != nil || got == nil || got.Name != "alice" {
		t.Fatalf("a service subscribing later holds %+v (err %v), want alice", got, err)
	}
}

// A peer's profile arriving on the node reaches the cache.
func TestAPeersProfileReachesTheService(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	ps := NewProfileService(n)
	p, data := signedProfile(t, "bob", time.Now())
	n.Deliver(swarm.Record{Topic: swarm.Topic(topicProfiles), NodeID: "peer-1", Key: hex.EncodeToString(p.PubKey), Body: data})
	if got, err := ps.Get(p.PubKey); err != nil || got == nil || got.Name != "bob" {
		t.Fatalf("Get = %+v, %v; want bob", got, err)
	}
}
