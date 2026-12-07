// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

//go:build wails

package main

import (
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/bbmumford/minerva/identity"
	minerva_messaging "github.com/bbmumford/minerva/messaging"
)

// GetMessages' history shows each message's text, sent and received, on
// every render.
func TestDecryptedHistoryShowsSentAndReceivedTextOnEveryRender(t *testing.T) {
	bus := minerva_messaging.NewLocalBus()
	t.Cleanup(func() { bus.Close() })
	open := func(self, peer *identity.Keypair) *minerva_messaging.Conversation {
		m, err := minerva_messaging.NewMessenger(&minerva_messaging.KeypairIdentity{KP: self}, bus)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		ch := conversationChannelID(ed25519.PublicKey(self.PublicKey), ed25519.PublicKey(peer.PublicKey))
		c, err := m.OpenConversation(ch, []minerva_messaging.PeerID{minerva_messaging.PeerIDFromBytes(peer.PublicKey)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	me, them := mustKeypair(t), mustKeypair(t)
	mine, theirs := open(me, them), open(them, me)
	if _, err := mine.Send(context.Background(), []byte("hello from me")); err != nil {
		t.Fatal(err)
	}
	if _, err := theirs.Send(context.Background(), []byte("hello back")); err != nil {
		t.Fatal(err)
	}
	for render := 1; render <= 2; render++ {
		msgs := decryptedHistory(mine)
		if len(msgs) != 2 {
			t.Fatalf("render %d: %d messages, want 2", render, len(msgs))
		}
		got := map[string]bool{}
		for _, m := range msgs {
			got[string(m.Body)] = true
		}
		if !got["hello from me"] || !got["hello back"] {
			t.Fatalf("render %d shows %q, want the sent and the received text", render, []string{string(msgs[0].Body), string(msgs[1].Body)})
		}
	}
}

func mustKeypair(t *testing.T) *identity.Keypair {
	t.Helper()
	kp, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return kp
}
