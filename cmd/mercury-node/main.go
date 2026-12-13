/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	mercury "github.com/bbmumford/mercury"
	"github.com/bbmumford/mercury/discovery"
	meshruntime "github.com/bbmumford/mercury/runtime/mesh"
	minerva_sdk "github.com/bbmumford/minerva/sdk"
	plutus "github.com/bbmumford/plutus"
	"github.com/bbmumford/plutus/observability/exporters"
)

// Usage:
//
//	mercury-node --roles=replicator,arbitrator --port=41641 --data-dir=./data
//	mercury-node --roles=replicator --stores=seller1pubkey,seller2pubkey
//	mercury-node --roles=arbitrator --arbitrator-key=./arb.key
//	mercury-node --headless  (all roles enabled)

func main() {
	roles := flag.String("roles", "replicator", "comma-separated: replicator,arbitrator,seller")
	port := flag.Int("port", 41641, "listen port")
	dataDir := flag.String("data-dir", "./mercury-data", "data directory")
	stores := flag.String("stores", "", "comma-separated store owner pubkeys (hex) to replicate")
	headless := flag.Bool("headless", false, "enable all roles")
	arbSpecs := flag.String("arbitrator-specs", "physical-goods", "comma-separated arbitrator specializations")
	arbLangs := flag.String("arbitrator-langs", "en", "comma-separated arbitrator languages")
	storeName := flag.String("store-name", "Mercury Store", "display name for seller store")
	storeDesc := flag.String("store-desc", "", "store description")
	categories := flag.String("categories", "", "comma-separated marketplace categories to subscribe")
	capacityMB := flag.Uint64("capacity-mb", 1024, "storage capacity in MB for replicator role")
	announce := flag.String("announce", "", "comma-separated custom announce addresses (e.g., wss://my-store.com:443)")
	dnsRecords := flag.String("dns-txt", "", "comma-separated DNS TXT records to publish")
	announceInterval := flag.Duration("announce-interval", 5*time.Minute, "how often to re-announce")
	relayURL := flag.String("relay", "", "ws:// or wss:// URL of the relay host this node joins the mesh through (required: the marketplace runs on the mesh)")
	relayBootstrap := flag.String("relay-bootstrap", "", "comma-separated relay node addresses for bootstrap (e.g., wss://relay1.mercury.net:443)")

	// balance-witness flags: RPC URLs used when --roles includes balance-witness.
	// Each URL is a direct HTTPS JSON-RPC endpoint for its chain. Esplora URL
	// points at a Blockstream-compatible BTC indexer.
	rpcEthereum := flag.String("rpc-ethereum", "", "Ethereum JSON-RPC URL (balance-witness)")
	rpcPolygon := flag.String("rpc-polygon", "", "Polygon JSON-RPC URL (balance-witness)")
	rpcArbitrum := flag.String("rpc-arbitrum", "", "Arbitrum JSON-RPC URL (balance-witness)")
	rpcBSC := flag.String("rpc-bsc", "", "BSC JSON-RPC URL (balance-witness)")
	esploraURL := flag.String("esplora-url", "", "BTC Esplora API URL (default https://blockstream.info/api)")
	// evmBalanceMode: "single" (the default) uses the per-chain rpc-* URLs.
	// "multi" ignores the single URLs and instead runs every chain through a
	// MultiRPCBalanceProvider over the stock public-RPC list, requiring
	// --evm-balance-quorum endpoints to agree before any balance is returned.
	// Both trust their RPC endpoints; a Portal Network light client would
	// make the balance trustless.
	evmBalanceMode := flag.String("evm-balance-mode", "single", "EVM balance provider mode: single (per-chain RPC URL) or multi (public-RPC quorum)")
	evmBalanceQuorum := flag.Int("evm-balance-quorum", 3, "number of RPC endpoints that must agree when --evm-balance-mode=multi")
	evmBalanceTimeout := flag.Duration("evm-balance-timeout", 8*time.Second, "wall-clock timeout per multi-RPC query")

	// Witness fee distribution: when enabled, mercury-node periodically sweeps
	// the maintainer pool balance and pays out individual witnesses based on
	// recorded attestation earnings. The signer key is a SEPARATE hot wallet
	// from the Offline Root / Platform Key — compromise is bounded to one
	// window's worth of fees. See plutus/witness/fee_distributor.go for the
	// full architectural note.
	distributeFees := flag.Bool("distribute-witness-fees", false, "enable periodic witness-fee distribution round")
	feeDistWindow := flag.Duration("fee-distribution-window", 24*time.Hour, "window covered by each distribution round (default 24h)")
	feeDistUseMulticall3 := flag.Bool("fee-distribution-use-multicall3", true, "use EVM Multicall3 batching when available (falls back to individual transfers)")
	feeDistMinPayout := flag.String("fee-distribution-min-payout", "0", "decimal dust threshold — below this, carry forward to next round")
	// Maintainer wallet config. Repeatable flag; each value:
	//   --maintainer-wallet='bitcoin|bc1qabc…|/var/mercury/btc.key|BTC_PASS'
	//   --maintainer-wallet='ethereum|0xabc…|C:\Users\op\eth.key|ETH_PASS'
	// Format: chainID|address|keypath|passenv   (passenv may be empty)
	//
	// The delimiter is deliberately '|' rather than ':' so Windows keyfile
	// paths with a drive letter (C:\path\...) don't get shredded by a naive
	// SplitN on ':'. A spec written with ':' separators is refused as
	// invalid; write it with '|'.
	maintainerWalletFlags := newMaintainerWalletFlag()
	flag.Var(maintainerWalletFlags, "maintainer-wallet", "per-chain maintainer wallet spec: chainID|address|keypath|passenv (repeatable)")

	// Shared mesh runtime role flags. When --mesh is enabled (default),
	// mercury-node brings up the shared _PACKAGES/mercury/runtime/mesh
	// Runtime alongside the existing role-specific loops. Every role is
	// enabled by default on mercury-node (mesh.MercuryNodeDefaults).
	meshEnabled := flag.Bool("mesh", true, "enable the shared mesh runtime (storage replicator + blob provider + relay + witness)")
	meshEnableReplicator := flag.Bool("enable-replicator", true, "mesh runtime: enable storage replicator role")
	meshEnableBlobProvider := flag.Bool("enable-blob-provider", true, "mesh runtime: enable distributed blob provider role")
	meshEnableRelay := flag.Bool("enable-relay", true, "mesh runtime: enable message relay role (store-and-forward)")
	meshEnableWitness := flag.Bool("enable-witness", true, "mesh runtime: enable BTC balance + tx witness roles (embedded Neutrino SPV)")
	meshStorageMaxPct := flag.Int("storage-max-pct", 70, "mesh runtime: hard disk-usage ceiling (%, default 70 for mercury-node)")
	meshStorageTargetHeadroom := flag.Int("storage-target-headroom-pct", 50, "mesh runtime: target free-space headroom (%)")
	meshStorageMinReserveGB := flag.Int("storage-min-reserve-gb", 5, "mesh runtime: minimum reserved free disk (GB)")
	meshStorageHardMinGB := flag.Int("storage-hard-min-gb", 2, "mesh runtime: absolute free-disk floor below which replication halts (GB)")
	meshFeeDistributionWindow := flag.Duration("mesh-fee-distribution-window", 24*time.Hour, "mesh runtime: fee-distribution window (default 24h)")

	// Neutrino (embedded BIP157/158 SPV) BTC witness options. When
	// btc-mode=neutrino the witness serves BTC balance queries from its own
	// P2P-synced light client — no Esplora, no bitcoind sidecar; it costs a
	// filter-header sync and disk for the filters it keeps.
	btcMode := flag.String("btc-mode", "esplora", "BTC balance backend: esplora|neutrino (core reserved for future)")
	neutrinoDataDir := flag.String("neutrino-data-dir", "", "neutrino SPV data dir (default <data-dir>/neutrino)")
	neutrinoPeers := flag.String("btc-peers", "", "comma-separated BTC P2P peers (host:port); empty → DNS seeds")
	neutrinoNet := flag.String("btc-network", "bitcoin", "BTC network: bitcoin|testnet|regtest|signet")
	btcBirthHeight := flag.Int("btc-birth-height", 850000, "earliest block to scan for maintainer-sponsored addresses (mid-2024 ~= 850000)")

	// OpenTelemetry observability flags. When --otel-endpoint is empty and
	// --metrics-listen is empty, the process falls back to stdout JSON span
	// output (zero-config dev mode).
	otelEndpoint := flag.String("otel-endpoint", "", "OTLP gRPC endpoint for traces (e.g. localhost:4317); empty = stdout")
	otelServiceName := flag.String("otel-service-name", "mercury-node", "service.name resource attribute reported with telemetry")
	metricsListen := flag.String("metrics-listen", "", "listen address for Prometheus /metrics endpoint (e.g. :9090); empty = disabled")
	flag.Parse()

	// Install OpenTelemetry providers before any Plutus/Mercury calls so
	// spans and metrics are captured from startup onwards.
	obsCtx, obsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	installed, err := exporters.Install(obsCtx, exporters.Options{
		OTLPEndpoint:   *otelEndpoint,
		ServiceName:    *otelServiceName,
		MetricsEnabled: *metricsListen != "",
		StdoutFallback: *otelEndpoint == "" && *metricsListen == "",
	})
	obsCancel()
	if err != nil {
		log.Fatalf("mercury-node: install telemetry: %v", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := installed.Shutdown(shutdownCtx); err != nil {
			log.Printf("mercury-node: telemetry shutdown: %v", err)
		}
	}()

	// Spin up the Prometheus scrape endpoint if the operator requested one.
	if *metricsListen != "" && installed.MetricsHandler != nil {
		mux := http.NewServeMux()
		mux.Handle("/metrics", installed.MetricsHandler)
		go func() {
			log.Printf("mercury-node: prometheus /metrics listening on %s", *metricsListen)
			srv := &http.Server{
				Addr:              *metricsListen,
				Handler:           mux,
				ReadHeaderTimeout: 5 * time.Second,
			}
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("mercury-node: metrics listener stopped: %v", err)
			}
		}()
	}

	// Determine active roles.
	activeRoles := parseRoles(*roles, *headless)
	log.Printf("mercury-node: starting with roles=%v port=%d data-dir=%s",
		activeRoles, *port, *dataDir)

	// Ensure data directory exists.
	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatalf("mercury-node: create data dir: %v", err)
	}

	// Parse categories.
	var cats []string
	if *categories != "" {
		cats = splitTrimmed(*categories)
	}

	// Build announce config if addresses or DNS records are provided.
	var annCfg *discovery.AnnounceConfig
	if *announce != "" || *dnsRecords != "" {
		annCfg = &discovery.AnnounceConfig{
			Interval: *announceInterval,
		}
		if *announce != "" {
			annCfg.Addresses = splitTrimmed(*announce)
		}
		if *dnsRecords != "" {
			annCfg.DNSRecords = splitTrimmed(*dnsRecords)
		}
	}

	// Parse relay bootstrap addresses for initial peer discovery.
	var relayAddrs []string
	if *relayBootstrap != "" {
		relayAddrs = splitTrimmed(*relayBootstrap)
		log.Printf("mercury-node: relay bootstrap addresses=%v", relayAddrs)
	}

	// The marketplace runs on the mesh: this node's swarm node is composed
	// over the relay host it joins through, keyed by the store's key.
	if *relayURL == "" {
		log.Fatalf("mercury-node: --relay is required: the marketplace runs on the mesh through a relay host")
	}
	_, nodeKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatalf("mercury-node: node key: %v", err)
	}
	relaySession, err := mercury.JoinRelayNode(context.Background(), *relayURL, nodeKey)
	if err != nil {
		log.Fatalf("mercury-node: %v", err)
	}
	defer func() {
		if err := relaySession.Close(); err != nil {
			log.Printf("mercury-node: closing the relay session: %v", err)
		}
	}()
	log.Printf("mercury-node: joined the mesh through relay %s", relaySession.Relay())

	// Build SDK config.
	cfg := mercury.Config{
		AppID:            "mercury",
		StoreName:        *storeName,
		StoreDescription: *storeDesc,
		Categories:       cats,
		AnnounceConfig:   annCfg,
		MinervaConfig: minerva_sdk.NodeConfig{
			AppID:           "mercury",
			ListenAddress:   fmt.Sprintf(":%d", *port),
			PersistencePath: *dataDir,
		},
		PlutusConfig:  plutus.Config{},
		Swarm:         relaySession.Node(),
		StoreOwnerKey: nodeKey,
	}

	// Initialize MercurySDK.
	sdk, err := mercury.New(cfg)
	if err != nil {
		log.Fatalf("mercury-node: init SDK: %v", err)
	}

	// Start the Minerva P2P node.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := sdk.Node.Start(ctx); err != nil {
		log.Fatalf("mercury-node: start minerva node: %v", err)
	}
	log.Printf("mercury-node: minerva node started, store=%s", sdk.StoreID())

	// Start the announce resolver (always — receives peer announcements).
	if err := sdk.AnnounceResolver.Start(ctx); err != nil {
		log.Printf("mercury-node: start announce resolver: %v", err)
	}

	// If relay bootstrap addresses are provided, create and start an
	// announcer that broadcasts this node's address to the relay peers.
	if len(relayAddrs) > 0 && sdk.Announcer == nil {
		bootstrapCfg := discovery.AnnounceConfig{
			Addresses:  relayAddrs,
			Interval:   *announceInterval,
			NodePubKey: sdk.PublicKey(),
		}
		sdk.Announcer = discovery.NewAnnouncer(bootstrapCfg, sdk.Swarm, sdk.Commerce.IdentityKey)
		log.Printf("mercury-node: created announcer from --relay-bootstrap, addresses=%v", relayAddrs)
	}

	// Start the announcer if custom addresses are configured.
	if sdk.Announcer != nil {
		go func() {
			if err := sdk.Announcer.Start(ctx); err != nil && ctx.Err() == nil {
				log.Printf("mercury-node: announcer stopped: %v", err)
			}
		}()
		if annCfg != nil {
			log.Printf("mercury-node: announcer started, addresses=%v", annCfg.Addresses)
		} else {
			log.Printf("mercury-node: announcer started via relay bootstrap")
		}
	}

	// Start enabled roles.
	if activeRoles["replicator"] {
		startReplicator(sdk, *stores, *capacityMB)
	}
	if activeRoles["arbitrator"] {
		startArbitrator(sdk, *arbSpecs, *arbLangs)
	}
	if activeRoles["seller"] {
		startSeller(sdk)
	}
	if activeRoles["balance-witness"] {
		rpcURLs := map[string]string{
			"ethereum": *rpcEthereum,
			"polygon":  *rpcPolygon,
			"arbitrum": *rpcArbitrum,
			"bsc":      *rpcBSC,
		}
		btcOpts := btcBalanceOptions{
			Mode:        *btcMode,
			EsploraURL:  *esploraURL,
			DataDir:     *neutrinoDataDir,
			Network:     *neutrinoNet,
			Peers:       splitTrimmed(*neutrinoPeers),
			BirthHeight: int32(*btcBirthHeight),
			DefaultDir:  *dataDir,
		}
		startBalanceWitness(ctx, sdk, rpcURLs, btcOpts, *evmBalanceMode, *evmBalanceQuorum, *evmBalanceTimeout)
	}

	if *distributeFees {
		wallets, err := loadMaintainerWallets(maintainerWalletFlags.specs)
		if err != nil {
			log.Fatalf("mercury-node: load maintainer wallets: %v", err)
		}
		startFeeDistributor(ctx, sdk, feeDistributorOptions{
			Window:            *feeDistWindow,
			UseMulticall3:     *feeDistUseMulticall3,
			MinPayoutDec:      *feeDistMinPayout,
			MaintainerWallets: wallets,
		})
	}

	// ------------------------------------------------------------------
	// Shared mesh runtime. Brings up storage replicator + blob provider +
	// message relay + witness with mesh.MercuryNodeDefaults. Runs
	// alongside the role-specific loops above —
	// both use the same MercurySDK instance so there's no duplicate
	// Minerva node.
	// ------------------------------------------------------------------
	var meshRuntime *meshruntime.Runtime
	if *meshEnabled {
		meshWallets, err := loadMaintainerWallets(maintainerWalletFlags.specs)
		if err != nil {
			log.Fatalf("mercury-node: [mesh] load maintainer wallets: %v", err)
		}
		meshMaintainers := make(map[string]meshruntime.MaintainerWallet, len(meshWallets))
		for chainID, w := range meshWallets {
			meshMaintainers[chainID] = meshruntime.MaintainerWallet{
				Address:       w.Address,
				KeyPath:       w.KeyPath,
				PassphraseEnv: w.PassphraseEnv,
			}
		}
		meshCfg := meshruntime.Config{
			Node:                         relaySession.Node(),
			EnableReplication:            *meshEnableReplicator,
			EnableBlobProvider:           *meshEnableBlobProvider,
			EnableMessageRelay:           *meshEnableRelay,
			EnableBalanceWitness:         *meshEnableWitness,
			EnableTxWitness:              *meshEnableWitness,
			StorageMaxPct:                *meshStorageMaxPct,
			StorageTargetHeadroomPct:     *meshStorageTargetHeadroom,
			StorageMinReserveGB:          *meshStorageMinReserveGB,
			StorageHardMinGB:             *meshStorageHardMinGB,
			NetworkBudgetMbps:            50,
			AppID:                        "mercury-node",
			DataDir:                      filepath.Join(*dataDir, "mesh"),
			NeutrinoBirthHeight:          *btcBirthHeight,
			RelayEndpoints:               relayAddrs,
			MaintainerWallets:            meshMaintainers,
			FeeDistributionWindow:        *meshFeeDistributionWindow,
			FeeDistributionUseMulticall3: *feeDistUseMulticall3,
		}
		if *meshEnableWitness {
			meshCfg.TxSubmitters = evmSubmitters(map[string]string{
				"ethereum": *rpcEthereum, "polygon": *rpcPolygon, "arbitrum": *rpcArbitrum, "bsc": *rpcBSC,
			})
		}
		rt, err := meshruntime.NewRuntime(meshCfg)
		if err != nil {
			log.Fatalf("mercury-node: [mesh] construct runtime: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			log.Fatalf("mercury-node: [mesh] start runtime: %v", err)
		}
		meshRuntime = rt
		log.Printf("mercury-node: [mesh] started, roles=%v", rt.Status().EnabledRoles)
	}

	// Status ticker: log status every 60 seconds.
	statusTicker := time.NewTicker(60 * time.Second)
	defer statusTicker.Stop()

	go func() {
		for {
			select {
			case <-statusTicker.C:
				logStatus(sdk, activeRoles)
			case <-ctx.Done():
				return
			}
		}
	}()

	// Block until SIGINT or SIGTERM.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("mercury-node: received %s, shutting down...", sig)

	// Graceful shutdown.
	cancel()

	// Stop the shared mesh runtime first so it tears down its role loops
	// before the underlying SDK's Minerva node stops.
	if meshRuntime != nil {
		if err := meshRuntime.Stop(); err != nil {
			log.Printf("mercury-node: [mesh] stop runtime: %v", err)
		}
	}

	// Stop announcer and resolver.
	if sdk.Announcer != nil {
		sdk.Announcer.Stop()
	}
	sdk.AnnounceResolver.Stop()

	if err := sdk.Node.Stop(); err != nil {
		log.Printf("mercury-node: stop minerva node: %v", err)
	}

	log.Printf("mercury-node: shutdown complete")
}

// parseRoles parses the --roles flag into a set of active role names.
// If headless is true, all roles are enabled regardless of the flag value.
func parseRoles(rolesStr string, headless bool) map[string]bool {
	if headless {
		return map[string]bool{
			"replicator": true,
			"arbitrator": true,
			"seller":     true,
		}
	}
	active := make(map[string]bool)
	for _, r := range splitTrimmed(rolesStr) {
		switch r {
		case "replicator", "arbitrator", "seller", "balance-witness":
			active[r] = true
		default:
			log.Printf("mercury-node: unknown role %q (valid: replicator, arbitrator, seller, balance-witness)", r)
		}
	}
	if len(active) == 0 {
		log.Fatal("mercury-node: no valid roles specified")
	}
	return active
}
