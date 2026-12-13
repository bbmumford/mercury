/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"context"
	"fmt"
	"log"
	"math/big"
	"strings"

	mercury "github.com/bbmumford/mercury"
	plutus "github.com/bbmumford/plutus"
	plutuswallet "github.com/bbmumford/plutus/wallet"
	plutuswitness "github.com/bbmumford/plutus/witness"
)

// startFeeDistributor boots the WitnessFeeDistributor on a ticker goroutine.
//
// SIGNER-KEY ARCHITECTURAL NOTE (for the deployment guide):
//
// The fee-distribution signer is a SEPARATE key from the Offline Root (OR) /
// Platform Key (PK) that signs protocol attestations and adapter descriptors.
// It is a hot-wallet key with custody of the maintainer pool balance only.
// Compromise of this key allows an attacker to steal at most one distribution
// window's worth of accumulated witness fees (typically 24h of fees), NOT the
// protocol's trust chain. Operators SHOULD:
//
//   - Rotate the fee-distribution signer on a regular cadence (monthly).
//   - Cap the pool balance by sweeping excess to cold storage.
//   - Store the key in an HSM or encrypted-at-rest secret manager, never on
//     disk as plaintext.
//   - Never reuse the OR/PK for this role; doing so elevates a hot-wallet
//     compromise into a protocol-wide trust compromise.
//
// This startup helper logs a warning when the signer key path is empty so
// operators cannot silently run the distributor in a no-op state.
func startFeeDistributor(ctx context.Context, sdk *mercury.MercurySDK, opts feeDistributorOptions) {
	if sdk.Commerce == nil {
		log.Printf("mercury-node: [fee-distributor] plutus SDK not available, skipping")
		return
	}
	if len(opts.MaintainerWallets) == 0 {
		log.Printf("mercury-node: [fee-distributor] WARNING: no --maintainer-wallet / --maintainer-wallets-config supplied; distributor will not start")
		return
	}

	keyFiles := map[string]string{}
	passphrases := map[string][]byte{}
	payoutAddresses := map[string]string{}
	for chainID, w := range opts.MaintainerWallets {
		if w.Address == "" {
			log.Printf("mercury-node: [fee-distributor] %s: empty address, skipping", chainID)
			continue
		}
		payoutAddresses[chainID] = w.Address
		if w.KeyPath == "" {
			log.Printf("mercury-node: [fee-distributor] %s: no key_path, signing disabled for this chain", chainID)
			continue
		}
		keyFiles[chainID] = w.KeyPath
		if w.PassphraseEnv != "" {
			pw, err := plutuswallet.PassphraseFromEnv(w.PassphraseEnv)
			if err != nil {
				log.Printf("mercury-node: [fee-distributor] %s: passphrase load: %v", chainID, err)
				continue
			}
			passphrases[chainID] = pw
		} else {
			passphrases[chainID] = nil
		}
	}
	if len(keyFiles) == 0 {
		log.Printf("mercury-node: [fee-distributor] no chains have signing keys configured; distributor will not start")
		return
	}

	signer, err := plutuswitness.NewWalletSigner(plutuswitness.WalletSignerConfig{
		KeyFiles:    keyFiles,
		Passphrases: passphrases,
	})
	if err != nil {
		log.Printf("mercury-node: [fee-distributor] construct wallet signer: %v", err)
		return
	}

	// EVM envelope finalizer — the clients map is empty: no live EVM client
	// (a Portal Network light client or a go-ethereum RPC client) is wired,
	// so EVM payouts are not finalized here.
	finalizer := &plutuswitness.EVMEnvelopeFinalizer{
		Clients: map[string]plutuswitness.EVMChainClient{},
	}
	finalizingSigner := &plutuswitness.FinalizingSigner{
		Inner:     signer,
		Finalizer: finalizer,
	}

	// Parse the dust threshold (decimal big integer in smallest chain units).
	minPayout := new(big.Int)
	if opts.MinPayoutDec != "" {
		if _, ok := minPayout.SetString(opts.MinPayoutDec, 10); !ok {
			log.Printf("mercury-node: [fee-distributor] invalid --fee-distribution-min-payout %q, using zero", opts.MinPayoutDec)
			minPayout = new(big.Int)
		}
	}

	distributor, err := sdk.Commerce.NewFeeDistributor(plutus.FeeDistributorHelperConfig{
		PayoutAddresses: payoutAddresses,
		Signer:          finalizingSigner,
		Window:          opts.Window,
		UseMulticall3:   opts.UseMulticall3,
		MinPayout:       minPayout,
	})
	if err != nil {
		log.Printf("mercury-node: [fee-distributor] construct distributor: %v", err)
		return
	}

	log.Printf("mercury-node: [fee-distributor] starting: window=%s multicall3=%v min-payout=%s chains=%v",
		opts.Window, opts.UseMulticall3, opts.MinPayoutDec, payoutAddresses)

	// Run every window unconditionally — mercury-node has no ORBTR-style
	// resource governor and is expected to be a dedicated node. The
	// distributor's own idempotency (dedupe by round ID) protects against
	// duplicate rounds if the process is restarted.
	go func() {
		if err := distributor.RunTicker(ctx); err != nil && ctx.Err() == nil {
			log.Printf("mercury-node: [fee-distributor] ticker exited: %v", err)
		}
	}()
}

// startSeller enables the seller role by activating the offline manager
// for pre-authorized order acceptance when the seller is away.
func startSeller(sdk *mercury.MercurySDK) {
	log.Printf("mercury-node: [seller] starting, store=%s", sdk.StoreID())

	// Purge any expired commitments on startup.
	purged := sdk.Offline.PurgeExpired()
	if purged > 0 {
		log.Printf("mercury-node: [seller] purged %d expired commitments", purged)
	}

	active := sdk.Offline.ActiveCommitments()
	log.Printf("mercury-node: [seller] %d active offline commitments", len(active))

	// Advertise the store on the replication directory.
	ctx := context.Background()
	if err := sdk.Replication.Advertise(ctx); err != nil {
		log.Printf("mercury-node: [seller] advertise store: %v", err)
	} else {
		log.Printf("mercury-node: [seller] store advertised on directory")
	}
}

// logStatus prints a periodic status summary to the log.
func logStatus(sdk *mercury.MercurySDK, activeRoles map[string]bool) {
	peers := sdk.Replication.PeerCount()
	pinned := sdk.Replication.PinnedStoreIDs()

	parts := []string{
		fmt.Sprintf("peers=%d", peers),
		fmt.Sprintf("pinned_stores=%d", len(pinned)),
	}

	if activeRoles["seller"] {
		commitments := sdk.Offline.ActiveCommitments()
		listings := sdk.Store.AllListings()
		parts = append(parts,
			fmt.Sprintf("listings=%d", len(listings)),
			fmt.Sprintf("offline_commitments=%d", len(commitments)),
		)
	}

	if activeRoles["arbitrator"] {
		// Note: active cases are tracked per-profile in the arbitration service.
		parts = append(parts, "arbitrator=active")
	}

	orders := sdk.Orders.List()
	parts = append(parts, fmt.Sprintf("orders=%d", len(orders)))

	log.Printf("mercury-node: [status] %s", strings.Join(parts, " "))
}
