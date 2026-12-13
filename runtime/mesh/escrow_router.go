// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/bbmumford/diststore/onchain"
	"github.com/bbmumford/plutus"
	"github.com/bbmumford/plutus/blob"
)

// ErrUnknownEscrow: no chain is known for an escrow address, so nothing is
// sent to it: a call routed to the wrong chain would spend gas on a contract
// that is not there, or on a different one at the same address.
var ErrUnknownEscrow = errors.New("mesh: no chain is known for this escrow address")

// challengeAnswerer answers an escrow's open storage challenge from the
// content held for it; plutus's blob.StorageEscrowClient and escrowRouter
// implement it.
type challengeAnswerer interface {
	AnswerChallengeAt(ctx context.Context, escrowAddress string, content []byte) (string, error)
}

// escrowChainEntry is one escrow address and its chain in the router's book.
type escrowChainEntry struct {
	Address string `json:"address"`
	Chain   string `json:"chain"`
}

// escrowRouter is the node's escrow client and verifier when the operator
// names escrow contracts per chain (PinningConfig.Escrows) instead of a
// client: each chain's escrow and factory clients come from the Plutus SDK's
// RelayStorageEscrow (no chain RPC: wallet-signed, sent and read through the
// witnesses), and calls by escrow address go to the chain the book names.
// The book learns an address when this node's factory creates the escrow,
// when this node verifies an awarded escrow on its offered chain, and from
// acceptances and holdings that name the chain (chainOf); an address none of
// these named is refused.
type escrowRouter struct {
	clients   map[string]*blob.StorageEscrowClient
	factories map[string]*blob.StorageEscrowFactoryClient
	chainOf   func(address string) (string, bool)
	store     jsonFileStore[escrowChainEntry]
	onErr     func(error)

	mu   sync.Mutex
	book map[string]string
}

// newEscrowRouter builds each chain's relayed clients and loads the book.
func newEscrowRouter(sdk *plutus.PlutusSDK, escrows map[string]plutus.RelayEscrowContracts, dataDir string,
	chainOf func(string) (string, bool), onErr func(error)) (*escrowRouter, error) {
	r := &escrowRouter{clients: map[string]*blob.StorageEscrowClient{}, factories: map[string]*blob.StorageEscrowFactoryClient{},
		chainOf: chainOf, onErr: onErr, book: map[string]string{},
		store: jsonFileStore[escrowChainEntry]{path: filepath.Join(dataDir, "pinning-escrow-chains.json")}}
	for chain, c := range escrows {
		client, factory, err := sdk.RelayStorageEscrow(chain, c)
		if err != nil {
			return nil, fmt.Errorf("mesh: escrow contracts on %s: %w", chain, err)
		}
		r.clients[chain], r.factories[chain] = client, factory
	}
	known, err := r.store.Load()
	if err != nil {
		return nil, fmt.Errorf("mesh: load escrow chains: %w", err)
	}
	for _, e := range known {
		r.book[strings.ToLower(e.Address)] = e.Chain
	}
	return r, nil
}

// learn records address as on chain and saves the book; a failed save keeps
// the entry for this run and is reported.
func (r *escrowRouter) learn(address, chain string) {
	key := strings.ToLower(address)
	r.mu.Lock()
	if r.book[key] == chain {
		r.mu.Unlock()
		return
	}
	r.book[key] = chain
	out := make([]escrowChainEntry, 0, len(r.book))
	for a, c := range r.book {
		out = append(out, escrowChainEntry{Address: a, Chain: c})
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	if err := r.store.Save(out); err != nil && r.onErr != nil {
		r.onErr(fmt.Errorf("mesh: save escrow chains: %w", err))
	}
}

// chainFor is address's chain from the book, else from chainOf (learnt).
func (r *escrowRouter) chainFor(address string) (string, error) {
	r.mu.Lock()
	chain, ok := r.book[strings.ToLower(address)]
	r.mu.Unlock()
	if !ok && r.chainOf != nil {
		if chain, ok = r.chainOf(address); ok {
			r.learn(address, chain)
		}
	}
	if !ok || r.clients[chain] == nil {
		return "", fmt.Errorf("%w: %s", ErrUnknownEscrow, address)
	}
	return chain, nil
}

func (r *escrowRouter) clientFor(address string) (*blob.StorageEscrowClient, error) {
	chain, err := r.chainFor(address)
	if err != nil {
		return nil, err
	}
	return r.clients[chain], nil
}

var (
	_ onchain.EscrowClient   = (*escrowRouter)(nil)
	_ onchain.EscrowVerifier = (*escrowRouter)(nil)
	_ challengeAnswerer      = (*escrowRouter)(nil)
)

func (r *escrowRouter) PostBond(ctx context.Context, address string) (string, error) {
	c, err := r.clientFor(address)
	if err != nil {
		return "", err
	}
	return c.PostBond(ctx, address)
}

func (r *escrowRouter) OpenChallengeAt(ctx context.Context, address string) (string, error) {
	c, err := r.clientFor(address)
	if err != nil {
		return "", err
	}
	return c.OpenChallengeAt(ctx, address)
}

func (r *escrowRouter) ExpireChallengeAt(ctx context.Context, address string) (string, error) {
	c, err := r.clientFor(address)
	if err != nil {
		return "", err
	}
	return c.ExpireChallengeAt(ctx, address)
}

func (r *escrowRouter) ReleaseWeekly(ctx context.Context, address string) (string, error) {
	c, err := r.clientFor(address)
	if err != nil {
		return "", err
	}
	return c.ReleaseWeekly(ctx, address)
}

func (r *escrowRouter) AnswerChallengeAt(ctx context.Context, address string, content []byte) (string, error) {
	c, err := r.clientFor(address)
	if err != nil {
		return "", err
	}
	return c.AnswerChallengeAt(ctx, address, content)
}

// VerifyEscrow checks address with the offered chain's factory and, once it
// passes, books the address on that chain.
func (r *escrowRouter) VerifyEscrow(ctx context.Context, address string, want onchain.CreateEscrowParams) error {
	f := r.factories[want.ChainID]
	if f == nil {
		return fmt.Errorf("mesh: no escrow contracts configured on %q", want.ChainID)
	}
	if err := f.VerifyEscrow(ctx, address, want); err != nil {
		return err
	}
	r.learn(address, want.ChainID)
	return nil
}

func (r *escrowRouter) Bonded(ctx context.Context, address string) (bool, error) {
	chain, err := r.chainFor(address)
	if err != nil {
		return false, err
	}
	return r.factories[chain].Bonded(ctx, address)
}

// bookingFactory is one chain's factory client for the seller side: each
// escrow it creates is booked on its chain, so the keeper's weekly releases
// route there.
type bookingFactory struct {
	chain  string
	f      *blob.StorageEscrowFactoryClient
	router *escrowRouter
}

func (b bookingFactory) AuthoriseFactory(ctx context.Context, amount *big.Int) (string, error) {
	return b.f.AuthoriseFactory(ctx, amount)
}

func (b bookingFactory) CreateEscrow(ctx context.Context, p onchain.CreateEscrowParams) (string, error) {
	addr, err := b.f.CreateEscrow(ctx, p)
	if err != nil {
		return "", err
	}
	b.router.learn(addr, b.chain)
	return addr, nil
}
