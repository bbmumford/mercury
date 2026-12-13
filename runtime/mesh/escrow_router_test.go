// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbmumford/diststore/onchain"
	plutus "github.com/bbmumford/plutus"
)

const (
	routerFactory = "0x00000000000000000000000000000000000000f1"
	routerToken   = "0x00000000000000000000000000000000000000e1"
	routerEscrow  = "0x00000000000000000000000000000000000000d1"
)

func escrowContracts() map[string]plutus.RelayEscrowContracts {
	return map[string]plutus.RelayEscrowContracts{"polygon": {Factory: routerFactory, Token: routerToken, MaxGasPriceWei: big.NewInt(100e9)}}
}

func routedRuntime(t *testing.T, pinning PinningConfig) *Runtime {
	t.Helper()
	r, _ := pinningRuntime(t, pinning)
	r.cfg.DataDir = t.TempDir()
	return r
}

// TestEscrowContractsBuildTheRouterAndFillPinning: per-chain escrow contracts
// with no client make the router the node's escrow client and verifier, give
// each chain a factory, and pay out to the wallet's own address there.
func TestEscrowContractsBuildTheRouterAndFillPinning(t *testing.T) {
	r := routedRuntime(t, PinningConfig{Escrows: escrowContracts()})
	if err := r.wireEscrowContracts(); err != nil {
		t.Fatal(err)
	}
	router, ok := r.cfg.EscrowClient.(*escrowRouter)
	if !ok || r.cfg.Pinning.Verifier != router {
		t.Fatalf("escrow client %T, verifier %T: want the router as both", r.cfg.EscrowClient, r.cfg.Pinning.Verifier)
	}
	if f, ok := r.cfg.Pinning.Factories["polygon"].(bookingFactory); !ok || f.chain != "polygon" || f.router != router {
		t.Fatalf("polygon's factory %+v", r.cfg.Pinning.Factories["polygon"])
	}
	own, err := r.plutus.ChainAddress("polygon")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.cfg.Pinning.PayoutAddresses["polygon"]; !strings.EqualFold(got, own) {
		t.Fatalf("payout %s, want the wallet's %s", got, own)
	}
}

// TestEscrowContractsRefuseWhatTheWalletCannotStandBehind: a payout address
// the wallet does not hold (it signs the bond), and a configured escrow
// client beside the contracts, start nothing.
func TestEscrowContractsRefuseWhatTheWalletCannotStandBehind(t *testing.T) {
	r := routedRuntime(t, PinningConfig{Escrows: escrowContracts(),
		PayoutAddresses: map[string]string{"polygon": "0x00000000000000000000000000000000000000b0"}})
	if err := r.wireEscrowContracts(); err == nil || !strings.Contains(err.Error(), "not the wallet's") {
		t.Fatalf("a payout the wallet does not hold: %v", err)
	}
	both := routedRuntime(t, PinningConfig{Escrows: escrowContracts()})
	both.cfg.EscrowClient = &fakeEscrowClient{}
	if err := both.wireEscrowContracts(); err == nil {
		t.Fatal("an escrow client and escrow contracts were both taken")
	}
	if r.cfg.EscrowClient != nil {
		t.Fatal("a refused configuration left an escrow client")
	}
}

// TestTheRouterSendsOnlyToAnEscrowWhoseChainItKnows: an address no acceptance,
// verification or creation named is refused before anything is read or
// sent; one an acceptance names on a configured chain is routed there and
// booked, and the book outlives the router.
func TestTheRouterSendsOnlyToAnEscrowWhoseChainItKnows(t *testing.T) {
	r := routedRuntime(t, PinningConfig{Escrows: escrowContracts()})
	if err := r.wireEscrowContracts(); err != nil {
		t.Fatal(err)
	}
	router := r.cfg.EscrowClient.(*escrowRouter)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for name, call := range map[string]func() error{
		"open":    func() error { _, err := router.OpenChallengeAt(ctx, routerEscrow); return err },
		"expire":  func() error { _, err := router.ExpireChallengeAt(ctx, routerEscrow); return err },
		"release": func() error { _, err := router.ReleaseWeekly(ctx, routerEscrow); return err },
		"bond":    func() error { _, err := router.PostBond(ctx, routerEscrow); return err },
		"answer":  func() error { _, err := router.AnswerChallengeAt(ctx, routerEscrow, []byte("x")); return err },
		"bonded":  func() error { _, err := router.Bonded(ctx, routerEscrow); return err },
	} {
		if err := call(); !errors.Is(err, ErrUnknownEscrow) {
			t.Fatalf("%s on an unknown escrow: %v, want ErrUnknownEscrow", name, err)
		}
	}
	holders := newBlobHolders(nil)
	holders.record("bafy", "peer-1", heldEscrow{chain: "ethereum", address: "0x00000000000000000000000000000000000000d2"})
	holders.record("bafy", "peer-2", heldEscrow{chain: "polygon", address: routerEscrow})
	r.mu.Lock()
	r.blobHolders = holders
	r.mu.Unlock()
	if _, err := router.OpenChallengeAt(ctx, "0x00000000000000000000000000000000000000D2"); !errors.Is(err, ErrUnknownEscrow) {
		t.Fatalf("an escrow on a chain with no contracts here: %v, want ErrUnknownEscrow", err)
	}
	if _, err := router.OpenChallengeAt(ctx, "0x"+strings.ToUpper(routerEscrow[2:])); err == nil || errors.Is(err, ErrUnknownEscrow) {
		t.Fatalf("an escrow an acceptance names on polygon was not routed: %v", err)
	}
	again, err := newEscrowRouter(r.plutus, escrowContracts(), r.cfg.DataDir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if chain, err := again.chainFor(routerEscrow); err != nil || chain != "polygon" {
		t.Fatalf("after a restart: %q, %v; want the booked polygon", chain, err)
	}
}

type fakeAnswerer struct {
	mu       sync.Mutex
	answered map[string]string
}

func (f *fakeAnswerer) AnswerChallengeAt(_ context.Context, escrow string, content []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answered[escrow] = string(content)
	return "0xtx", nil
}

type fakeHeld struct {
	pins    map[string]time.Time
	content map[string]string
}

func (f *fakeHeld) Pin(cid string, until time.Time) { f.pins[cid] = until }
func (f *fakeHeld) Get(_ context.Context, cid string) ([]byte, error) {
	c, ok := f.content[cid]
	if !ok {
		return nil, errors.New("blob not found")
	}
	return []byte(c), nil
}

// TestTheResponderPinsEachHoldingAndAnswersFromItsContent: every holding is
// pinned for its term, each escrow's challenge is answered from its own
// CID's content, and content that cannot be read is reported, not answered.
func TestTheResponderPinsEachHoldingAndAnswersFromItsContent(t *testing.T) {
	r, _ := pinningRuntime(t, PinningConfig{})
	until := time.Unix(1_900_000_000, 0)
	held := []onchain.Holding{
		{CID: "bafy-a", EscrowChain: "polygon", EscrowAddress: "0xea", Until: until},
		{CID: "bafy-b", EscrowChain: "polygon", EscrowAddress: "0xeb", Until: until.Add(time.Hour)},
		{CID: "bafy-gone", EscrowChain: "polygon", EscrowAddress: "0xec", Until: until},
	}
	blobs := &fakeHeld{pins: map[string]time.Time{}, content: map[string]string{"bafy-a": "file a", "bafy-b": "file b"}}
	ans := &fakeAnswerer{answered: map[string]string{}}
	r.answerHoldingsOnce(context.Background(), held, ans, blobs)
	for _, h := range held {
		if !blobs.pins[h.CID].Equal(h.Until) {
			t.Fatalf("%s pinned until %s, want %s", h.CID, blobs.pins[h.CID], h.Until)
		}
	}
	if len(ans.answered) != 2 || ans.answered["0xea"] != "file a" || ans.answered["0xeb"] != "file b" {
		t.Fatalf("answered %v", ans.answered)
	}
	if last := r.status.snapshot().LastError; !strings.Contains(last, "bafy-gone") {
		t.Fatalf("an unreadable holding was not reported: %q", last)
	}
}

// TestAReplicatorNeedsAnEscrowClientThatAnswersChallenges: a bonded replicator
// that could not answer its escrow's challenges would lose its bond.
func TestAReplicatorNeedsAnEscrowClientThatAnswersChallenges(t *testing.T) {
	r, _ := pinningRuntime(t, PinningConfig{Policy: onchain.PinPolicyConfig{Enabled: true}, Verifier: &escrowRouter{}})
	r.cfg.EscrowClient = &fakeEscrowClient{}
	if err := r.startPinning(context.Background()); err == nil || !strings.Contains(err.Error(), "answers storage challenges") {
		t.Fatalf("a replicator whose client cannot answer started: %v", err)
	}
}
