// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/bbmumford/diststore/onchain"
)

func acceptanceAt(t *testing.T, priv ed25519.PrivateKey, cid, escrow string) []byte {
	t.Helper()
	acc := onchain.PinAcceptance{RequestID: "req-1", CID: cid, ReplicatorID: "r", EscrowChain: "polygon",
		EscrowAddress: escrow, AcceptedAtUnixMs: time.Now().UnixMilli()}
	if err := acc.Sign(priv); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(&acc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestTheHolderRecordResolvesEachHoldersOwnEscrow: a CID held by two
// replicators has two escrows, and a miss by one is reported to that
// holder's escrow only; an unknown holder or CID resolves to nothing, and a
// later acceptance from the same holder replaces its address.
func TestTheHolderRecordResolvesEachHoldersOwnEscrow(t *testing.T) {
	selfPub, _ := key(t)
	_, aPriv := key(t)
	_, bPriv := key(t)
	h := newBlobHolders(selfPub)
	h.OnBroadcast(onchain.TopicPinAccept, "holder-a", acceptanceAt(t, aPriv, "bafy-1", "0xea"))
	h.OnBroadcast(onchain.TopicPinAccept, "holder-b", acceptanceAt(t, bPriv, "bafy-1", "0xeb"))
	for holder, want := range map[string]string{"holder-a": "0xea", "holder-b": "0xeb"} {
		if got, ok := h.EscrowAddressFor("bafy-1", holder); !ok || got != want {
			t.Fatalf("%s: %q, %t; want %q", holder, got, ok, want)
		}
	}
	for _, q := range [][2]string{{"bafy-1", "holder-c"}, {"bafy-2", "holder-a"}} {
		if got, ok := h.EscrowAddressFor(q[0], q[1]); ok {
			t.Fatalf("%v resolved to %q", q, got)
		}
	}
	h.OnBroadcast(onchain.TopicPinAccept, "holder-a", acceptanceAt(t, aPriv, "bafy-1", "0xea2"))
	if got, _ := h.EscrowAddressFor("bafy-1", "holder-a"); got != "0xea2" {
		t.Fatalf("a later acceptance left %q", got)
	}
}

// TestTheChallengerResolvesEscrowsFromTheHolderRecord: with no configured
// resolver the challenger asks the holder record; a configured one wins.
func TestTheChallengerResolvesEscrowsFromTheHolderRecord(t *testing.T) {
	selfPub, _ := key(t)
	_, aPriv := key(t)
	h := newBlobHolders(selfPub)
	h.OnBroadcast(onchain.TopicPinAccept, "holder-a", acceptanceAt(t, aPriv, "bafy-1", "0xea"))
	r := &Runtime{blobHolders: h}
	if got, ok := r.escrowResolver().EscrowAddressFor("bafy-1", "holder-a"); !ok || got != "0xea" {
		t.Fatalf("holder record: %q, %t", got, ok)
	}
	r.cfg.EscrowResolver = &mapResolver{m: map[string]string{"bafy-1/holder-a": "0xconfigured"}}
	if got, _ := r.escrowResolver().EscrowAddressFor("bafy-1", "holder-a"); got != "0xconfigured" {
		t.Fatalf("configured resolver not used: %q", got)
	}
	if (&Runtime{}).escrowResolver() != nil {
		t.Fatal("a runtime with neither resolved")
	}
}
