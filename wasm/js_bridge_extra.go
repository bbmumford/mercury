//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 *
 * Additional JS-callable bridge methods wired into window.Mercury.
 * These extend js_bridge.go with the set of functions the marketplace
 * example expects: identity/auth, passkeys, listings/browse/categories,
 * orders (confirm/dispute), conversations, peers, reviews, profile
 * updates, disputes, and the synchronous Mercury.state snapshot.
 */
package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"strings"
	"syscall/js"
	"time"

	plutusWallet "github.com/bbmumford/plutus/wallet"
)

// --- Identity / auth ---

// generateMnemonic returns a fresh 24-word BIP39 mnemonic as a JS array.
// Synchronous (not a Promise) because the UI calls it from a click handler.
// Mercury.generateMnemonic() -> string[]
func (b *jsBridge) generateMnemonic(this js.Value, args []js.Value) interface{} {
	mnemonic, err := plutusWallet.GenerateMnemonic()
	if err != nil {
		js.Global().Get("console").Call("error", "generateMnemonic: "+err.Error())
		return js.ValueOf([]interface{}{})
	}
	words := strings.Fields(mnemonic)
	out := make([]interface{}, len(words))
	for i, w := range words {
		out[i] = w
	}
	return js.ValueOf(out)
}

// createIdentity derives an Ed25519 identity from a BIP39 mnemonic and
// installs it as the current session identity.
// Mercury.createIdentity(mnemonic) -> Promise<{pubkey, displayName}>
func (b *jsBridge) createIdentity(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("createIdentity: requires mnemonic")
		}
		mnemonic, err := coerceMnemonic(args[0])
		if err != nil {
			return nil, fmt.Errorf("createIdentity: %w", err)
		}
		seed, err := plutusWallet.MnemonicToSeed(mnemonic, "")
		if err != nil {
			return nil, fmt.Errorf("createIdentity: %w", err)
		}
		if err := b.setIdentityFromSeed(seed); err != nil {
			return nil, fmt.Errorf("createIdentity: %w", err)
		}
		b.mu.Lock()
		b.mnemonic = mnemonic
		b.mu.Unlock()
		b.publishState()
		return map[string]interface{}{
			"pubkey":      b.pubHex(),
			"displayName": "",
		}, nil
	})
}

// logout clears the in-memory session state but leaves registered passkey
// metadata intact so the user can sign in again with the same passkey.
// Mercury.logout()
func (b *jsBridge) logout(this js.Value, args []js.Value) interface{} {
	b.mu.Lock()
	b.authenticated = false
	b.mnemonic = ""
	b.currentName = ""
	b.mu.Unlock()
	b.publishState()
	return nil
}

// getMnemonic returns the current identity's 24-word mnemonic as a JS array,
// or an empty array if the identity was generated from raw entropy or the
// user is logged out.
// Mercury.getMnemonic() -> string[]
func (b *jsBridge) getMnemonic(this js.Value, args []js.Value) interface{} {
	b.mu.RLock()
	mnemonic := b.mnemonic
	b.mu.RUnlock()
	if mnemonic == "" {
		return js.ValueOf([]interface{}{})
	}
	words := strings.Fields(mnemonic)
	out := make([]interface{}, len(words))
	for i, w := range words {
		out[i] = w
	}
	return js.ValueOf(out)
}

// getIdentity returns the current identity, or null if logged out.
// Mercury.getIdentity() -> {pubKey, name, joinedAt} | null
func (b *jsBridge) getIdentity(this js.Value, args []js.Value) interface{} {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.authenticated {
		return js.Null()
	}
	return mapToJSObject(map[string]interface{}{
		"pubKey":   hex.EncodeToString(b.identityPub),
		"name":     b.currentName,
		"joinedAt": b.joinedAt.Format(time.RFC3339),
	})
}

// --- Passkeys ---
//
// The WebAuthn ceremony (navigator.credentials.create / get) happens in JS.
// The Go bridge only tracks metadata so the Settings UI can render the list.
// Real PRF-based seed unlock is delegated to Minerva's PasskeyManager, which
// the marketplace example invokes via its own JS glue code and then calls
// authenticatePasskey() here to mark the session authenticated.

// registerPasskey records metadata for a newly registered passkey.
// Mercury.registerPasskey(label?) -> Promise<{id, label, createdAt}>
func (b *jsBridge) registerPasskey(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		label := ""
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			label = args[0].String()
		}
		b.mu.RLock()
		n := len(b.passkeys)
		b.mu.RUnlock()
		if label == "" {
			label = fmt.Sprintf("Passkey %d", n+1)
		}
		id, err := generateRandomID()
		if err != nil {
			return nil, fmt.Errorf("registerPasskey: %w", err)
		}
		rec := passkeyRecord{
			ID:        id,
			Label:     label,
			CreatedAt: time.Now(),
		}
		b.mu.Lock()
		b.passkeys = append(b.passkeys, rec)
		b.mu.Unlock()
		b.publishState()
		return map[string]interface{}{
			"id":        rec.ID,
			"label":     rec.Label,
			"createdAt": rec.CreatedAt.Format(time.RFC3339),
		}, nil
	})
}

// authenticatePasskey flips the session to authenticated, assuming the JS
// layer has completed the WebAuthn PRF unlock and installed the seed via
// createIdentity. Returns the current pubkey.
// Mercury.authenticatePasskey() -> Promise<{pubkey}>
func (b *jsBridge) authenticatePasskey(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		b.mu.RLock()
		hasPK := len(b.passkeys) > 0
		b.mu.RUnlock()
		if !hasPK {
			return nil, fmt.Errorf("authenticatePasskey: no passkey registered")
		}
		b.mu.Lock()
		b.authenticated = true
		b.mu.Unlock()
		b.publishState()
		return map[string]interface{}{"pubkey": b.pubHex()}, nil
	})
}

// getPasskeys returns registered passkey metadata.
// Mercury.getPasskeys() -> Promise<[{id, label, createdAt}]>
func (b *jsBridge) getPasskeys(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		b.mu.RLock()
		defer b.mu.RUnlock()
		out := make([]map[string]interface{}, len(b.passkeys))
		for i, p := range b.passkeys {
			out[i] = map[string]interface{}{
				"id":        p.ID,
				"label":     p.Label,
				"createdAt": p.CreatedAt.Format(time.RFC3339),
			}
		}
		return out, nil
	})
}

// removePasskey unregisters a passkey by credential ID.
// Mercury.removePasskey(credentialId) -> Promise<void>
func (b *jsBridge) removePasskey(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("removePasskey: requires credentialId")
		}
		id := args[0].String()
		b.mu.Lock()
		found := false
		for i, p := range b.passkeys {
			if p.ID == id {
				b.passkeys = append(b.passkeys[:i], b.passkeys[i+1:]...)
				found = true
				break
			}
		}
		b.mu.Unlock()
		if !found {
			return nil, fmt.Errorf("removePasskey: credential %s not found", id)
		}
		b.publishState()
		return nil, nil
	})
}

// --- State snapshot ---

// buildState constructs the Mercury.state object the UI reads synchronously.
func (b *jsBridge) buildState() js.Value {
	b.mu.RLock()
	defer b.mu.RUnlock()

	passkeys := make([]interface{}, len(b.passkeys))
	for i, p := range b.passkeys {
		passkeys[i] = mapToJSObject(map[string]interface{}{
			"id":        p.ID,
			"label":     p.Label,
			"createdAt": p.CreatedAt.Format(time.RFC3339),
		})
	}

	var currentUser interface{} = js.Null()
	pubHex := hex.EncodeToString(b.identityPub)
	if b.authenticated {
		currentUser = mapToJSObject(map[string]interface{}{
			"pubkey":      pubHex,
			"displayName": b.currentName,
			"avatar":      firstChar(b.currentName),
		})
	}

	obj := js.Global().Get("Object").New()
	obj.Set("authenticated", b.authenticated)
	obj.Set("currentUser", currentUser)
	obj.Set("pubkey", pubHex)
	obj.Set("passkeys", js.ValueOf(passkeys))
	obj.Set("conversations", js.ValueOf([]interface{}{}))
	obj.Set("listings", js.ValueOf([]interface{}{}))
	obj.Set("peers", js.ValueOf([]interface{}{}))
	return obj
}

// publishState re-publishes the current state snapshot to window.Mercury.state.
// Called from mutation paths (login/logout, profile update, passkey changes).
func (b *jsBridge) publishState() {
	mercury := js.Global().Get("Mercury")
	if mercury.IsUndefined() || mercury.IsNull() {
		return
	}
	mercury.Set("state", b.buildState())
}

// --- Helpers used by the extension methods ---

// coerceMnemonic accepts either a JS string (space-separated words) or a JS
// array of strings and returns a canonical space-joined mnemonic.
func coerceMnemonic(v js.Value) (string, error) {
	if v.IsUndefined() || v.IsNull() {
		return "", fmt.Errorf("mnemonic is required")
	}
	if v.Type() == js.TypeString {
		return strings.Join(strings.Fields(v.String()), " "), nil
	}
	n := v.Length()
	words := make([]string, 0, n)
	for i := 0; i < n; i++ {
		w := strings.TrimSpace(v.Index(i).String())
		if w == "" {
			continue
		}
		words = append(words, w)
	}
	return strings.Join(words, " "), nil
}

// ed25519PubEqual compares two public keys by raw bytes.
func ed25519PubEqual(a, b ed25519.PublicKey) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// formatPrice renders a uint64 minor-unit price as a currency-qualified
// decimal string. Decimals are inferred from the currency code.
func formatPrice(v uint64, currency string) string {
	if currency == "" {
		return fmt.Sprintf("%d", v)
	}
	decimals := 2
	switch strings.ToUpper(currency) {
	case "BTC":
		decimals = 8
	case "ETH":
		decimals = 18
	case "USDC", "USDT":
		decimals = 6
	}
	div := uint64(1)
	for i := 0; i < decimals; i++ {
		div *= 10
	}
	whole := v / div
	frac := v % div
	return fmt.Sprintf("%d.%0*d %s", whole, decimals, frac, currency)
}

// shortHex returns a truncated form of a long hex string suitable for UI
// display (first 6 + last 4 characters separated by an ellipsis).
func shortHex(s string) string {
	if len(s) <= 10 {
		return s
	}
	return s[:6] + "..." + s[len(s)-4:]
}

// firstChar returns the uppercase first character of s, or "U" if s is empty.
func firstChar(s string) string {
	if s == "" {
		return "U"
	}
	return strings.ToUpper(s[:1])
}

// mapToJSObject builds a JS Object from a Go map, walking nested values.
func mapToJSObject(m map[string]interface{}) js.Value {
	obj := js.Global().Get("Object").New()
	for k, v := range m {
		obj.Set(k, goToJS(v))
	}
	return obj
}

// humanizeDuration renders a Duration as a short human string ("12h", "2d").
func humanizeDuration(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	hours := int(d / time.Hour)
	if hours >= 24 {
		days := hours / 24
		return fmt.Sprintf("%dd", days)
	}
	if hours >= 1 {
		return fmt.Sprintf("%dh", hours)
	}
	mins := int(d / time.Minute)
	return fmt.Sprintf("%dm", mins)
}

// goToJS converts a Go value into a js.Value, with support for nested maps
// and slices (unlike plain js.ValueOf which rejects nested maps).
func goToJS(v interface{}) interface{} {
	switch val := v.(type) {
	case nil:
		return js.Null()
	case map[string]interface{}:
		return mapToJSObject(val)
	case []interface{}:
		out := make([]interface{}, len(val))
		for i, e := range val {
			out[i] = goToJS(e)
		}
		return js.ValueOf(out)
	case []map[string]interface{}:
		out := make([]interface{}, len(val))
		for i, e := range val {
			out[i] = mapToJSObject(e)
		}
		return js.ValueOf(out)
	case []string:
		out := make([]interface{}, len(val))
		for i, s := range val {
			out[i] = s
		}
		return js.ValueOf(out)
	default:
		return js.ValueOf(val)
	}
}
