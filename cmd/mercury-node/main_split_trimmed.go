/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	mercury "github.com/bbmumford/mercury"
	"github.com/bbmumford/mercury/arbitration"
	"github.com/bbmumford/mercury/store"
	plutusbtc "github.com/bbmumford/plutus/adapter/btc"
	plutusevm "github.com/bbmumford/plutus/adapter/evm"
	plutuswitness "github.com/bbmumford/plutus/witness"
)

// splitTrimmed splits a comma-separated string and trims whitespace from each element.
func splitTrimmed(s string) []string {
	parts := strings.Split(s, ",")
	var result []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

// startReplicator initializes the replicator role: sets capacity and pins
// any stores specified via --stores.
func startReplicator(sdk *mercury.MercurySDK, storesFlag string, capacityMB uint64) {
	log.Printf("mercury-node: [replicator] starting, capacity=%dMB", capacityMB)

	sdk.Replication.SetCapacity(capacityMB)

	if storesFlag == "" {
		log.Printf("mercury-node: [replicator] no --stores specified, will accept ad-hoc pin requests")
		return
	}

	pubkeys := splitTrimmed(storesFlag)
	log.Printf("mercury-node: [replicator] pinning %d stores", len(pubkeys))

	for _, pkHex := range pubkeys {
		pkBytes, err := hex.DecodeString(pkHex)
		if err != nil {
			log.Printf("mercury-node: [replicator] invalid pubkey hex %q: %v", pkHex, err)
			continue
		}

		// Create a minimal StoreRoot for the initial pin. The replication manager
		// will sync the full root from the network once connected.
		storeRoot := store.StoreRoot{
			OwnerPubKey: pkBytes,
			Version:     0,
			Timestamp:   time.Now(),
		}

		ctx := context.Background()
		if err := sdk.Replication.Replicate(ctx, storeRoot); err != nil {
			log.Printf("mercury-node: [replicator] pin store %s: %v", pkHex[:16]+"...", err)
			continue
		}
		log.Printf("mercury-node: [replicator] pinned store %s", pkHex[:16]+"...")
	}
}

// startArbitrator registers this node as an arbitrator in the Plutus registry
// and sets up the Mercury arbitrator profile.
func startArbitrator(sdk *mercury.MercurySDK, specsStr, langsStr string) {
	specs := splitTrimmed(specsStr)
	langs := splitTrimmed(langsStr)

	log.Printf("mercury-node: [arbitrator] starting, specs=%v langs=%v", specs, langs)

	profile := arbitration.MercuryArbitratorProfile{
		PlutusPubKey:    sdk.PublicKey(),
		Specializations: specs,
		Languages:       langs,
		ResponseTime:    24 * time.Hour,
		MaxConcurrent:   10,
	}

	if err := sdk.Arbitration.RegisterAsArbitrator(profile); err != nil {
		log.Printf("mercury-node: [arbitrator] registration failed: %v", err)
		log.Printf("mercury-node: [arbitrator] ensure this key is registered in Plutus first")
		return
	}

	log.Printf("mercury-node: [arbitrator] registered as arbitrator")
}

// httpRPCTransport implements plutusevm.MeshTransport over direct HTTPS
// JSON-RPC. Used only by the balance-witness role — normal Plutus clients go
// through the witness mesh. Each chain maps to one rpcURL; the transport
// ignores the chainID arg on a per-instance basis (each instance is already
// bound to its chain).
type httpRPCTransport struct {
	rpcURL string
	client *http.Client
	id     atomic.Uint64
}

func newHTTPRPCTransport(rpcURL string) *httpRPCTransport {
	return &httpRPCTransport{
		rpcURL: rpcURL,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (t *httpRPCTransport) SendRPC(ctx context.Context, chainID string, method string, params []byte) (json.RawMessage, error) {
	if len(params) == 0 {
		params = []byte("[]")
	}
	body, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  json.RawMessage(params),
		"id":      t.id.Add(1),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.rpcURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	// The body is read whole below or its read error returned; a close error
	// after that changes nothing the caller gets.
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("rpc HTTP %d: %s", resp.StatusCode, string(raw))
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("rpc decode: %w", err)
	}
	if env.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", env.Error.Code, env.Error.Message)
	}
	return env.Result, nil
}

// startBalanceWitness registers ChainBalanceProviders for every chain the user
// supplied an RPC URL for, then runs the BalanceVerifier in witness mode.
//
// Costs (an estimate for one witness):
//   - 1 vCPU / 2 GB VPS: ~$5/mo
//   - Polygon RPC (Alchemy free): $0
//   - Ethereum archive RPC: $49/mo for Growth tier, or ~$200/mo self-hosted
//   - Blockstream Esplora: $0
//
// A Polygon+BTC witness can run free-tier indefinitely.
// btcBalanceOptions captures all BTC-backend-selection flags so the
// startBalanceWitness signature doesn't keep growing unboundedly as more BTC
// backends are added.
type btcBalanceOptions struct {
	Mode        string   // "esplora" | "neutrino"
	EsploraURL  string   // used when Mode=="esplora"
	DataDir     string   // neutrino header/filter DB root (overrides DefaultDir)
	DefaultDir  string   // fallback when DataDir is empty
	Network     string   // bitcoin|testnet|regtest|signet
	Peers       []string // empty → DNS seeds
	BirthHeight int32    // earliest block to scan for address activity
}

func startBalanceWitness(ctx context.Context, sdk *mercury.MercurySDK, rpcURLs map[string]string, btcOpts btcBalanceOptions, evmMode string, evmQuorum int, evmTimeout time.Duration) {
	if sdk.Commerce == nil || sdk.Commerce.BalanceVerifier == nil {
		log.Printf("mercury-node: [balance-witness] plutus BalanceVerifier not available, skipping")
		return
	}
	verifier := sdk.Commerce.BalanceVerifier

	registered := []string{}
	switch evmMode {
	case "multi":
		// Public-RPC quorum mode. Per chain, wrap every default endpoint in a
		// local httpRPCTransport and hand the bundle to
		// MultiRPCBalanceProvider. Operators with chain-specific overrides
		// (e.g. a private Alchemy URL) can still use --rpc-<chain> in single
		// mode; mixed mode is deliberately not supported — pick one trust
		// model per witness.
		for _, chainID := range []string{"ethereum", "polygon", "arbitrum", "bsc"} {
			specs := plutusevm.DefaultEndpointsFor(chainID)
			if len(specs) == 0 {
				log.Printf("mercury-node: [balance-witness] no default endpoints for %s, skipping", chainID)
				continue
			}
			endpoints := make([]plutusevm.RPCEndpoint, 0, len(specs))
			for _, s := range specs {
				endpoints = append(endpoints, plutusevm.RPCEndpoint{
					Name:           s.Name,
					Transport:      newHTTPRPCTransport(s.RPCURL),
					ChainID:        s.ChainID,
					NativeDecimals: 18,
				})
			}
			provider, err := plutusevm.NewMultiRPCBalanceProvider(endpoints, evmQuorum, evmTimeout, chainID)
			if err != nil {
				log.Printf("mercury-node: [balance-witness] %s multi-rpc: %v", chainID, err)
				continue
			}
			verifier.RegisterProvider(chainID, provider)
			registered = append(registered, fmt.Sprintf("%s(multi %d/%d)", chainID, provider.Quorum(), provider.EndpointCount()))
		}
	default: // "single" (and anything unknown)
		if evmMode != "single" {
			log.Printf("mercury-node: [balance-witness] unknown --evm-balance-mode=%q, falling back to single", evmMode)
		}
		for chainID, url := range rpcURLs {
			if url == "" {
				continue
			}
			transport := newHTTPRPCTransport(url)
			client, err := plutusevm.NewEVMClient(transport, chainID)
			if err != nil {
				log.Printf("mercury-node: [balance-witness] %s: %v", chainID, err)
				continue
			}
			provider, err := plutusevm.NewEVMBalanceProvider(client, 18)
			if err != nil {
				log.Printf("mercury-node: [balance-witness] %s provider: %v", chainID, err)
				continue
			}
			verifier.RegisterProvider(chainID, provider)
			registered = append(registered, chainID)
		}
	}

	switch btcOpts.Mode {
	case "neutrino":
		neutrinoDir := btcOpts.DataDir
		if neutrinoDir == "" {
			neutrinoDir = filepath.Join(btcOpts.DefaultDir, "neutrino")
		}
		if err := os.MkdirAll(neutrinoDir, 0o755); err != nil {
			log.Printf("mercury-node: [balance-witness] create neutrino dir: %v — falling back to esplora", err)
			btcProvider := plutusbtc.NewEsploraBalanceProvider(btcOpts.EsploraURL, nil)
			verifier.RegisterProvider("bitcoin", btcProvider)
			registered = append(registered, "bitcoin(esplora-fallback)")
			break
		}
		np, err := plutusbtc.NewNeutrinoBalanceProvider(neutrinoDir, btcOpts.Network, btcOpts.Peers, btcOpts.BirthHeight)
		if err != nil {
			log.Printf("mercury-node: [balance-witness] neutrino init failed: %v — falling back to esplora", err)
			btcProvider := plutusbtc.NewEsploraBalanceProvider(btcOpts.EsploraURL, nil)
			verifier.RegisterProvider("bitcoin", btcProvider)
			registered = append(registered, "bitcoin(esplora-fallback)")
			break
		}
		if err := np.Start(ctx); err != nil {
			log.Printf("mercury-node: [balance-witness] neutrino start failed: %v — falling back to esplora", err)
			_ = np.Stop()
			btcProvider := plutusbtc.NewEsploraBalanceProvider(btcOpts.EsploraURL, nil)
			verifier.RegisterProvider("bitcoin", btcProvider)
			registered = append(registered, "bitcoin(esplora-fallback)")
			break
		}
		verifier.RegisterProvider("bitcoin", np)
		registered = append(registered, fmt.Sprintf("bitcoin(neutrino net=%s birth=%d)", btcOpts.Network, btcOpts.BirthHeight))
		// Shutdown on ctx cancel.
		go func() {
			<-ctx.Done()
			if err := np.Stop(); err != nil {
				log.Printf("mercury-node: [balance-witness] neutrino stop: %v", err)
			}
		}()
	default:
		if btcOpts.Mode != "" && btcOpts.Mode != "esplora" {
			log.Printf("mercury-node: [balance-witness] unknown --btc-mode=%q, defaulting to esplora", btcOpts.Mode)
		}
		btcProvider := plutusbtc.NewEsploraBalanceProvider(btcOpts.EsploraURL, nil)
		verifier.RegisterProvider("bitcoin", btcProvider)
		registered = append(registered, "bitcoin")
	}

	log.Printf("mercury-node: [balance-witness] starting, chains=%v", registered)
	go func() {
		if err := verifier.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("mercury-node: [balance-witness] stopped: %v", err)
		}
	}()
	_ = plutuswitness.BalancePolicy // referenced to document default quorum
}

// feeDistributorOptions bundles the --distribute-witness-fees CLI flags so
// startFeeDistributor's signature stays compact.
type feeDistributorOptions struct {
	Window            time.Duration
	UseMulticall3     bool
	MinPayoutDec      string
	MaintainerWallets map[string]maintainerWalletEntry
}

// maintainerWalletEntry mirrors the mesh_embed MaintainerWalletConfig shape:
// an on-chain address, an encrypted-keyfile path, and the env var holding
// the passphrase for that keyfile. Defined locally so mercury-node does not
// depend on the ORBTR agent package.
type maintainerWalletEntry struct {
	Address       string `toml:"address"`
	KeyPath       string `toml:"key_path"`
	PassphraseEnv string `toml:"passphrase_env"`
}

// maintainerWalletFlag implements flag.Value so --maintainer-wallet can be
// repeated on the command line. Each call appends one spec of the form
// "chainID:address:keypath:passenv".
type maintainerWalletFlag struct {
	specs []string
}

func newMaintainerWalletFlag() *maintainerWalletFlag { return &maintainerWalletFlag{} }

func (f *maintainerWalletFlag) String() string { return strings.Join(f.specs, ",") }

func (f *maintainerWalletFlag) Set(s string) error {
	if s == "" {
		return fmt.Errorf("empty maintainer-wallet spec")
	}
	f.specs = append(f.specs, s)
	return nil
}

// loadMaintainerWallets resolves the final per-chain wallet map from the
// repeated --maintainer-wallet CLI specs. Format per spec:
//
//	chainID|address|keypath[|passenv]
//
// passenv is optional; if omitted, the keyfile is treated as unencrypted
// (matching wallet.PassphraseFromEnv semantics when the env var is unset).
// The '|' delimiter is chosen deliberately so Windows keyfile paths with
// a drive letter (C:\path\to\key.json) pass through intact — a ':'
// delimiter would shred them at the drive-letter colon.
//
// For richer config (e.g. per-chain witness capabilities), operators should
// run the ORBTR agent with its mesh_embed TOML config instead — this helper
// deliberately keeps the mercury-node surface minimal.
func loadMaintainerWallets(cliSpecs []string) (map[string]maintainerWalletEntry, error) {
	out := map[string]maintainerWalletEntry{}
	for _, spec := range cliSpecs {
		parts := strings.SplitN(spec, "|", 4)
		if len(parts) < 3 {
			return nil, fmt.Errorf("invalid --maintainer-wallet %q (need chainID|address|keypath[|passenv])", spec)
		}
		chainID := strings.ToLower(strings.TrimSpace(parts[0]))
		if chainID == "" {
			return nil, fmt.Errorf("invalid --maintainer-wallet %q: empty chain ID", spec)
		}
		entry := maintainerWalletEntry{
			Address: strings.TrimSpace(parts[1]),
			KeyPath: strings.TrimSpace(parts[2]),
		}
		if len(parts) == 4 {
			entry.PassphraseEnv = strings.TrimSpace(parts[3])
		}
		out[chainID] = entry
	}
	return out, nil
}

// evmSubmitters is one EVM client per chain given an RPC URL; the mesh
// runtime serves broadcast requests on each of those chains with it.
func evmSubmitters(rpcURLs map[string]string) map[string]plutuswitness.TxSubmitter {
	out := make(map[string]plutuswitness.TxSubmitter)
	for chainID, url := range rpcURLs {
		if url == "" {
			continue
		}
		client, err := plutusevm.NewEVMClient(newHTTPRPCTransport(url), chainID)
		if err != nil {
			log.Printf("mercury-node: [mesh] broadcast submitter %s: %v", chainID, err)
			continue
		}
		out[chainID] = client
	}
	return out
}
