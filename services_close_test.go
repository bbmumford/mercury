/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package mercury

import (
	"testing"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/mercury/store"
	"github.com/bbmumford/plutus/canonical"
	"github.com/bbmumford/swarm"
)

// Stop releases every subscription the SDK's services made on the host node,
// its plutus SDK's included, and an SDK built again on the same node is each
// topic's only subscriber.
func TestStopReleasesEverySubscription(t *testing.T) {
	n := swarmtopic.NewLoopback("self")
	topics := []swarm.Topic{
		"mercury.profiles",
		"mercury.reviews",
		"mercury.reports",
		"mercury.cat.books",
		store.TopicStoreDirectory,
		store.TopicStoreReplicate,
		swarm.Topic(canonical.WitnessTopic()),
		swarm.Topic(canonical.ArbitratorTopic()),
	}
	for round := 0; round < 2; round++ {
		sdk, err := New(Config{Swarm: n, Categories: []string{"books"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, topic := range topics {
			if got := n.Subscribers(topic); got != 1 {
				t.Fatalf("round %d: %s has %d subscribers, want 1", round, topic, got)
			}
		}
		sdk.Stop()
		sdk.Stop()
		for _, topic := range topics {
			if got := n.Subscribers(topic); got != 0 {
				t.Fatalf("round %d: %s has %d subscribers after Stop, want 0", round, topic, got)
			}
		}
	}
}
