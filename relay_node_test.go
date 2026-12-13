// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mercury

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	minerva_sdk "github.com/bbmumford/minerva/sdk"
)

// TestANativeProcessComposesItsNodeOverARelay: JoinRelayNode's session proves
// the relay it dialled, and a node keyed by the given key is what the relay
// authenticated; no URL or no key composes nothing.
func TestANativeProcessComposesItsNodeOverARelay(t *testing.T) {
	_, relayKey, _ := ed25519.GenerateKey(rand.Reader)
	relay, err := minerva_sdk.NewRelayTransport(relayKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(relay)
	defer srv.Close()
	defer func() {
		if err := relay.Close(); err != nil {
			t.Errorf("closing the relay: %v", err)
		}
	}()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, err := JoinRelayNode(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
	}()
	if s.Relay() != relay.LocalID() {
		t.Fatalf("the session proved %q, want the relay %q", s.Relay(), relay.LocalID())
	}
	if s.Node() == nil {
		t.Fatal("no node was composed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(relay.Peers()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if peers := relay.Peers(); len(peers) != 1 || !relay.Authenticated(peers[0]) {
		t.Fatalf("the relay's peers %v: want the process's node, authenticated", peers)
	}
	if _, err := JoinRelayNode(ctx, "", key); err == nil {
		t.Fatal("a node was composed with no relay URL")
	}
	if _, err := JoinRelayNode(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil); err == nil {
		t.Fatal("a node was composed with no key")
	}
}
