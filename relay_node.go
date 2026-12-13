// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mercury

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	minerva_identity "github.com/bbmumford/minerva/identity"
	minerva_sdk "github.com/bbmumford/minerva/sdk"
)

// RelayDialTimeout bounds opening a relay's WebSocket; minerva's JoinRelay
// bounds the hello that follows.
const RelayDialTimeout = 10 * time.Second

// JoinRelayNode composes a native process's swarm node over the relay host at
// url (ws:// or wss://), keyed by key, as a browser's is: the WebSocket is
// opened (minerva_sdk.DialRelay), the hello proves each side to the other,
// and the session's Node is what Config.Swarm and the mesh runtime's
// Config.Node take. mercury-node and the desktop app run their marketplace on
// it; with no relay they start none, since a marketplace with no swarm node
// reaches no peer. The session lives until Close, or until the relay
// connection ends.
func JoinRelayNode(ctx context.Context, url string, key ed25519.PrivateKey) (*minerva_sdk.RelaySession, error) {
	if url == "" {
		return nil, errors.New("mercury: no relay URL")
	}
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("mercury: a relay node needs an Ed25519 private key")
	}
	dctx, cancel := context.WithTimeout(ctx, RelayDialTimeout)
	conn, err := minerva_sdk.DialRelay(dctx, url)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("mercury: %w", err)
	}
	kp := &minerva_identity.Keypair{PublicKey: key.Public().(ed25519.PublicKey), PrivateKey: key}
	session, err := minerva_sdk.JoinRelay(ctx, kp, conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("mercury: join relay %s: %w", url, err)
	}
	return session, nil
}
