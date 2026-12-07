// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

//go:build js && wasm

package main

import (
	"context"
	"testing"
	"time"

	"github.com/bbmumford/minerva/identity"
	minerva_messaging "github.com/bbmumford/minerva/messaging"
)

// The conversation renderer shows each message's text, sent and received,
// on every render.
func TestConversationRendererShowsSentAndReceivedTextOnEveryRender(t *testing.T) {
	bus := minerva_messaging.NewLocalBus()
	t.Cleanup(func() { bus.Close() })
	open := func(self, peer *identity.Keypair) *minerva_messaging.Conversation {
		m, err := minerva_messaging.NewMessenger(&minerva_messaging.KeypairIdentity{KP: self}, bus)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		c, err := m.OpenConversation("render", []minerva_messaging.PeerID{minerva_messaging.PeerIDFromBytes(peer.PublicKey)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	me, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	them, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	mine, theirs := open(me, them), open(them, me)
	if _, err := mine.Send(context.Background(), []byte("hello from me")); err != nil {
		t.Fatal(err)
	}
	if _, err := theirs.Send(context.Background(), []byte("hello back")); err != nil {
		t.Fatal(err)
	}
	b := &jsBridge{identityPub: me.PublicKey}
	for render := 1; render <= 2; render++ {
		rows := b.marshalConvMessages(mine, mine.History(time.Time{}))
		got := map[string]bool{}
		for _, r := range rows {
			got[r["content"].(string)] = true
		}
		if len(rows) != 2 || !got["hello from me"] || !got["hello back"] {
			t.Fatalf("render %d shows %v, want the sent and the received text", render, rows)
		}
	}
}
