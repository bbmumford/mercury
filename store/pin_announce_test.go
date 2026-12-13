/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"errors"
	"testing"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// refusingNode is a loopback node whose broadcasts fail while refuse is set,
// as a stopped or unwired swarm node's do.
type refusingNode struct {
	*swarmtopic.Loopback
	refuse bool
}

func (n *refusingNode) Broadcast(topic swarm.Topic, body []byte) error {
	if n.refuse {
		return errors.New("node refused the broadcast")
	}
	return n.Loopback.Broadcast(topic, body)
}

// A pin whose announcement cannot be published is reported and taken back, so
// replicating the same root again (once the node sends) succeeds instead of
// answering ErrStaleVersion for a pin no peer heard of.
func TestReplicateReportsAPinItCouldNotAnnounce(t *testing.T) {
	node := &refusingNode{Loopback: swarmtopic.NewLoopback("self"), refuse: true}
	sm := testStoreManager(t)
	if err := sm.AddListing(testListing("item-1")); err != nil {
		t.Fatalf("AddListing: %v", err)
	}
	root, err := sm.Publish()
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	rm := NewReplicationManager(sm, node)
	repPub, repPriv := generateKeypair(t)
	rm.SetReplicatorIdentity(repPub, repPriv)

	if err := rm.Replicate(t.Context(), *root); err == nil {
		t.Fatal("Replicate reported success for a pin it could not announce")
	}
	if rm.IsPinned(sm.StoreID()) {
		t.Fatal("the unannounced pin is still held")
	}

	node.refuse = false
	if err := rm.Replicate(t.Context(), *root); err != nil {
		t.Fatalf("Replicate once the node sends: %v", err)
	}
	if !rm.IsPinned(sm.StoreID()) || rm.PinnedVersion(sm.StoreID()) != root.Version {
		t.Fatal("the announced pin is not held at the root's version")
	}
}
