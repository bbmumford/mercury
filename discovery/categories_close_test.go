/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package discovery

import (
	"testing"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// Unsubscribe releases the category's subscription on the node, Close
// releases every remaining one and refuses later subscriptions, and a manager
// built again on the same node is each topic's only subscriber.
func TestCategorySubscriptionsAreReleased(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	cm := NewCategoryManager(n)
	for _, c := range []string{"books", "games"} {
		if err := cm.Subscribe(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := cm.Unsubscribe("books"); err != nil {
		t.Fatal(err)
	}
	if subs := n.Subscribers(swarm.Topic(topicPrefix + "books")); subs != 0 {
		t.Fatalf("books has %d subscribers after Unsubscribe, want 0", subs)
	}
	cm.Close()
	cm.Close()
	if subs := n.Subscribers(swarm.Topic(topicPrefix + "games")); subs != 0 {
		t.Fatalf("games has %d subscribers after Close, want 0", subs)
	}
	if err := cm.Subscribe("games"); err == nil {
		t.Fatal("a closed manager subscribed")
	}
	again := NewCategoryManager(n)
	defer again.Close()
	if err := again.Subscribe("games"); err != nil {
		t.Fatal(err)
	}
	if subs := n.Subscribers(swarm.Topic(topicPrefix + "games")); subs != 1 {
		t.Fatalf("games has %d subscribers after a rebuild, want 1", subs)
	}
}
