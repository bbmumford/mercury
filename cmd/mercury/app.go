// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

//go:build wails

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	mercury "github.com/bbmumford/mercury"
	meshruntime "github.com/bbmumford/mercury/runtime/mesh"
	minerva_sdk "github.com/bbmumford/minerva/sdk"
	plutus "github.com/bbmumford/plutus"

	minerva_messaging "github.com/bbmumford/minerva/messaging"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// conversationChannelID returns the deterministic ChannelID for a 1:1 chat
// between a and b, regardless of the argument order. Both peers must
// compute the same ID so they open the same Conversation; using the
// lexicographic sort of hex pubkeys is the cheapest way to guarantee that.
func conversationChannelID(a, b ed25519.PublicKey) minerva_messaging.ChannelID {
	aHex := hex.EncodeToString(a)
	bHex := hex.EncodeToString(b)
	if aHex > bHex {
		aHex, bHex = bHex, aHex
	}
	return minerva_messaging.ChannelID("mercury.dm." + aHex + ":" + bHex)
}

// OrderParams holds the parameters for creating a new order from the frontend.
type OrderParams struct {
	ListingID string `json:"listingId"`
	VariantID string `json:"variantId,omitempty"`
	Quantity  int    `json:"quantity"`
	ChainID   string `json:"chainId"`
	Message   string `json:"message,omitempty"`
}

// SystemInfo describes the host operating system and runtime — returned to
// the frontend so it can conditionally render desktop-only UI elements.
type SystemInfo struct {
	OS        string `json:"os"`        // runtime.GOOS (windows, darwin, linux)
	Arch      string `json:"arch"`      // runtime.GOARCH (amd64, arm64)
	GoVersion string `json:"goVersion"` // runtime.Version()
	NumCPU    int    `json:"numCpu"`
	DataDir   string `json:"dataDir"`   // configured persistence directory
	IsDesktop bool   `json:"isDesktop"` // always true in the Wails build
}

// App is the Wails application backend. It wraps MercurySDK and exposes
// bound methods callable from the JavaScript frontend.
type App struct {
	ctx     context.Context
	sdk     *mercury.MercurySDK
	dataDir string

	// mesh is the shared mesh-participation runtime brought up during
	// startup when MeshSettings.Enabled is true (default). Exposes a
	// Status() accessor to the frontend so the UI can show "I'm
	// seeding X pieces, witnessing BTC, etc." See GetMeshStatus.
	mesh *meshruntime.Runtime

	// relay is the session with the relay host the app's swarm node is
	// composed over (MeshSettings.RelayURL); the marketplace runs on its node.
	relay *minerva_sdk.RelaySession
}

// MeshSettings captures the desktop-runtime subset of
// meshruntime.Config that's user-tweakable from the Wails frontend.
// Non-settings fields (DataDir / NeutrinoBirthHeight / AppID) are
// derived at startup rather than round-tripped through the UI.
//
// Persistence path: <dataDir>/mesh-settings.json. Missing file →
// the desktop defaults (StorageMaxPct=50, headroom=25).
//
// The frontend's settings panel (frontend/index.html) reads and writes
// these through GetMeshSettings / SetMeshSettings below; the runtime
// reads them when the app starts, so a change takes effect at the next
// start.
type MeshSettings struct {
	// RelayURL is the ws:// or wss:// URL of the relay host the app joins
	// the mesh through; its node carries the marketplace. Empty starts no
	// marketplace: it would reach no peer.
	RelayURL string `json:"relayUrl,omitempty"`

	Enabled              bool `json:"enabled"`
	EnableReplication    bool `json:"enableReplication"`
	EnableBlobProvider   bool `json:"enableBlobProvider"`
	EnableMessageRelay   bool `json:"enableMessageRelay"`
	EnableBalanceWitness bool `json:"enableBalanceWitness"`
	EnableTxWitness      bool `json:"enableTxWitness"`
	StorageMaxPct        int  `json:"storageMaxPct"`
	StorageHeadroomPct   int  `json:"storageHeadroomPct"`
	StorageMinReserveGB  int  `json:"storageMinReserveGB"`

	// FeeDistributionHours is the fee-distribution cadence in hours
	// (6/12/24/48). Zero means the runtime's default (24h).
	FeeDistributionHours int `json:"feeDistributionHours"`

	// MaintainerWallets lists per-chain maintainer wallet configuration.
	// Nil / empty disables fee distribution entirely.
	MaintainerWallets []MaintainerWalletSetting `json:"maintainerWallets,omitempty"`
}

// MaintainerWalletSetting is the frontend-facing shape of a per-chain
// maintainer wallet. Mirrors meshruntime.MaintainerWallet plus an
// explicit ChainID so the list can round-trip as an ordered array in
// JSON.
type MaintainerWalletSetting struct {
	ChainID       string `json:"chainId"`
	Address       string `json:"address"`
	KeyPath       string `json:"keyPath"`
	PassphraseEnv string `json:"passphraseEnv"`
}

// defaultMeshSettings returns the desktop defaults (mesh.WailsDesktopDefaults).
// Low storage quota because the user's primary workload is the desktop
// UI itself — mesh participation runs in the background.
func defaultMeshSettings() MeshSettings {
	return MeshSettings{
		Enabled:              true,
		EnableReplication:    true,
		EnableBlobProvider:   true,
		EnableMessageRelay:   true,
		EnableBalanceWitness: true,
		EnableTxWitness:      true,
		StorageMaxPct:        50,
		StorageHeadroomPct:   25,
		StorageMinReserveGB:  10,
		FeeDistributionHours: 24,
	}
}

// NewApp creates a new App instance.
func NewApp() *App {
	return &App{}
}

// defaultDataDir returns a sensible platform-specific data directory
// (~/.mercury on unix, %APPDATA%\mercury on windows).
func defaultDataDir() string {
	if cfg, err := os.UserConfigDir(); err == nil {
		return cfg + string(os.PathSeparator) + "mercury"
	}
	if home, err := os.UserHomeDir(); err == nil {
		return home + string(os.PathSeparator) + ".mercury"
	}
	return ".mercury"
}

// startup is called when the Wails app starts. It initializes the MercurySDK
// and starts the Minerva P2P node.
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	a.dataDir = defaultDataDir()

	settings := a.loadMeshSettings()
	if settings.RelayURL == "" {
		log.Printf("mercury-desktop: no relay set; the marketplace starts once one is set in the mesh settings")
		return
	}
	_, nodeKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Printf("mercury-desktop: node key: %v", err)
		return
	}
	session, err := mercury.JoinRelayNode(ctx, settings.RelayURL, nodeKey)
	if err != nil {
		log.Printf("mercury-desktop: %v", err)
		return
	}
	a.relay = session

	cfg := mercury.Config{
		AppID:         "mercury",
		StoreName:     "My Store",
		PlutusConfig:  plutus.Config{},
		Swarm:         session.Node(),
		StoreOwnerKey: nodeKey,
	}

	sdk, err := mercury.New(cfg)
	if err != nil {
		log.Printf("mercury-desktop: init SDK: %v", err)
		return
	}
	a.sdk = sdk

	if err := sdk.Node.Start(ctx); err != nil {
		log.Printf("mercury-desktop: start minerva node: %v", err)
		return
	}

	// Start Mercury-owned background loops (arbitrator liveness re-publish, ...).
	sdk.Start(ctx)

	// Bring up the shared mesh runtime (the desktop defaults).
	// Errors are logged but do not abort startup — the desktop UI stays
	// usable even when mesh participation cannot start.
	if settings.Enabled {
		if err := a.startMeshRuntime(ctx, settings); err != nil {
			log.Printf("mercury-desktop: [mesh] start runtime: %v", err)
		} else {
			log.Printf("mercury-desktop: [mesh] started, roles=%v", a.mesh.Status().EnabledRoles)
		}
	}

	log.Printf("mercury-desktop: started, store=%s", sdk.StoreID())
}

// shutdown is called when the Wails app is closing. It stops the Minerva node
// and cleans up resources.
func (a *App) shutdown(ctx context.Context) {
	if a.sdk == nil {
		return
	}

	// Stop the mesh runtime first so it tears down its role loops before
	// the underlying SDK's Minerva node stops.
	if a.mesh != nil {
		if err := a.mesh.Stop(); err != nil {
			log.Printf("mercury-desktop: [mesh] stop runtime: %v", err)
		}
	}

	a.sdk.Stop()

	if err := a.sdk.Node.Stop(); err != nil {
		log.Printf("mercury-desktop: stop minerva node: %v", err)
	}
	if a.relay != nil {
		_ = a.relay.Close()
	}

	log.Printf("mercury-desktop: shutdown complete")
}

// startMeshRuntime builds the shared mesh.Runtime from the provided
// settings plus desktop-appropriate fixed values (DataDir rooted under
// the app data dir, AppID="mercury-desktop"). Safe to call at most
// once per App lifetime — subsequent calls are no-ops.
func (a *App) startMeshRuntime(ctx context.Context, settings MeshSettings) error {
	if a.mesh != nil {
		return nil
	}
	feeWindow := time.Duration(settings.FeeDistributionHours) * time.Hour
	if feeWindow <= 0 {
		feeWindow = 24 * time.Hour
	}
	var wallets map[string]meshruntime.MaintainerWallet
	if len(settings.MaintainerWallets) > 0 {
		wallets = make(map[string]meshruntime.MaintainerWallet, len(settings.MaintainerWallets))
		for _, w := range settings.MaintainerWallets {
			if w.ChainID == "" {
				continue
			}
			wallets[w.ChainID] = meshruntime.MaintainerWallet{
				Address:       w.Address,
				KeyPath:       w.KeyPath,
				PassphraseEnv: w.PassphraseEnv,
			}
		}
	}
	if a.relay == nil {
		return fmt.Errorf("mercury-desktop: the mesh runtime needs the relay's node")
	}
	cfg := meshruntime.Config{
		Node:                         a.relay.Node(),
		EnableReplication:            settings.EnableReplication,
		EnableBlobProvider:           settings.EnableBlobProvider,
		EnableMessageRelay:           settings.EnableMessageRelay,
		EnableBalanceWitness:         settings.EnableBalanceWitness,
		EnableTxWitness:              settings.EnableTxWitness,
		StorageMaxPct:                settings.StorageMaxPct,
		StorageTargetHeadroomPct:     settings.StorageHeadroomPct,
		StorageMinReserveGB:          settings.StorageMinReserveGB,
		StorageHardMinGB:             2,
		NetworkBudgetMbps:            10,
		AppID:                        "mercury-desktop",
		DataDir:                      filepath.Join(a.dataDir, "mesh"),
		MaintainerWallets:            wallets,
		FeeDistributionWindow:        feeWindow,
		FeeDistributionUseMulticall3: true,
	}
	cfg.ApplyDefaults(a.dataDir)
	rt, err := meshruntime.NewRuntime(cfg)
	if err != nil {
		return err
	}
	if err := rt.Start(ctx); err != nil {
		return err
	}
	a.mesh = rt
	return nil
}

// loadMeshSettings returns the user's persisted mesh settings, or the
// desktop defaults when no settings file exists. The JSON
// file lives at <dataDir>/mesh-settings.json; a read failure degrades
// silently to defaults so a corrupted file never prevents startup.
func (a *App) loadMeshSettings() MeshSettings {
	if a.dataDir == "" {
		return defaultMeshSettings()
	}
	path := filepath.Join(a.dataDir, "mesh-settings.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return defaultMeshSettings()
	}
	var s MeshSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		log.Printf("mercury-desktop: [mesh] settings parse failed, using defaults: %v", err)
		return defaultMeshSettings()
	}
	return s
}

// GetMeshSettings returns the persisted mesh settings for the
// frontend.
func (a *App) GetMeshSettings() MeshSettings {
	return a.loadMeshSettings()
}

// SetMeshSettings persists new mesh settings to disk. The runtime is
// NOT restarted — changes take effect on next app launch.
// TODO: tear the runtime down and start it again in place, so a change
// applies without a relaunch.
func (a *App) SetMeshSettings(settings MeshSettings) error {
	if a.dataDir == "" {
		return fmt.Errorf("data dir not initialized")
	}
	if err := os.MkdirAll(a.dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	raw, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	path := filepath.Join(a.dataDir, "mesh-settings.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fmt.Errorf("write settings: %w", err)
	}
	return nil
}

// GetMeshStatus returns the shared mesh runtime's status snapshot for
// the desktop UI. When the runtime is not running (e.g. disabled in
// settings or failed to start), returns a zero-valued Status.
func (a *App) GetMeshStatus() meshruntime.Status {
	if a.mesh == nil {
		return meshruntime.Status{}
	}
	return a.mesh.Status()
}

// randomHex returns n random hex characters.
func randomHex(n int) string {
	b := make([]byte, n/2+1)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

// ---------------------------------------------------------------------------
// Native-only desktop methods
//
// These methods are exposed only in the Wails build and give the marketplace
// UI access to OS integration that is impossible from the browser/WASM target.
// The frontend can detect Wails by checking `window.runtime` and conditionally
// render menu items that invoke these bindings.

// ---------------------------------------------------------------------------

// OpenDataDir reveals the Mercury data directory in the OS file manager
// (Explorer on Windows, Finder on macOS, xdg-open on Linux). The directory
// is created if it does not yet exist so the reveal call always succeeds.
func (a *App) OpenDataDir() error {
	if a.dataDir == "" {
		a.dataDir = defaultDataDir()
	}
	if err := os.MkdirAll(a.dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	wailsruntime.BrowserOpenURL(a.ctx, "file://"+a.dataDir)
	return nil
}

// ImportIdentityFromFile opens a native file-picker and returns the bytes
// of the selected identity file. Typical use: the frontend triggers this,
// receives the bytes, and hands them to the SDK to load an existing wallet.
// Returns an empty byte slice if the user cancels.
func (a *App) ImportIdentityFromFile() ([]byte, error) {
	path, err := wailsruntime.OpenFileDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Import Mercury Identity",
		Filters: []wailsruntime.FileFilter{
			{DisplayName: "Mercury Identity (*.key, *.json)", Pattern: "*.key;*.json"},
			{DisplayName: "All Files", Pattern: "*.*"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("open dialog: %w", err)
	}
	if path == "" {
		return nil, nil // user cancelled
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read identity file: %w", err)
	}
	return data, nil
}

// ExportWalletToFile opens a native save dialog and writes the provided
// wallet bytes to the chosen path. Returns the written path on success, or
// an empty string if the user cancels.
func (a *App) ExportWalletToFile(data []byte) (string, error) {
	path, err := wailsruntime.SaveFileDialog(a.ctx, wailsruntime.SaveDialogOptions{
		Title:           "Export Mercury Wallet",
		DefaultFilename: fmt.Sprintf("mercury-wallet-%d.json", time.Now().Unix()),
		Filters: []wailsruntime.FileFilter{
			{DisplayName: "Mercury Wallet (*.json)", Pattern: "*.json"},
		},
	})
	if err != nil {
		return "", fmt.Errorf("save dialog: %w", err)
	}
	if path == "" {
		return "", nil // user cancelled
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("write wallet file: %w", err)
	}
	return path, nil
}

// MinimizeToTray minimizes the window to the taskbar. Wails v2 does not ship
// a cross-platform system tray — a real tray requires the v3 preview or a
// third-party systray library. Until Mercury adopts one, this method simply
// hides the window (closest native equivalent) and logs a note so the
// frontend can surface the caveat in a tooltip.
func (a *App) MinimizeToTray() {
	wailsruntime.WindowHide(a.ctx)
	log.Printf("mercury-desktop: window hidden (system tray not yet available in Wails v2)")
}

// GetSystemInfo returns host OS/arch info for the frontend to conditionally
// render desktop-only menu items and show diagnostic details.
func (a *App) GetSystemInfo() SystemInfo {
	return SystemInfo{
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		GoVersion: runtime.Version(),
		NumCPU:    runtime.NumCPU(),
		DataDir:   a.dataDir,
		IsDesktop: true,
	}
}
