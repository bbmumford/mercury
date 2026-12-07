//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/arbitration"

	plutusArb "github.com/bbmumford/plutus/arbitrator"
)

// fileDispute opens a dispute against an order by id (UI-friendly wrapper).
// Records a DisputeCase for later retrieval via getDisputes/getDispute.
// Mercury.fileDispute(orderId, reason) -> Promise<{caseId, orderID, status, reason}>
func (b *jsBridge) fileDispute(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("fileDispute: requires orderId and reason")
		}
		id := args[0].String()
		reason := args[1].String()
		o, err := b.orderMgr.Dispute(id, reason)
		if err != nil {
			return nil, fmt.Errorf("fileDispute: %w", err)
		}
		caseID, idErr := generateRandomID()
		if idErr != nil {
			return nil, fmt.Errorf("fileDispute: %w", idErr)
		}
		dc := &arbitration.DisputeCase{
			ID:      caseID,
			OrderID: o.Intent.ID,
			FiledBy: b.identityPub,
			Reason:  reason,
			Status:  arbitration.DisputeFiled,
			FiledAt: time.Now(),
		}
		b.mu.Lock()
		b.disputes[caseID] = dc
		b.mu.Unlock()
		return map[string]interface{}{
			"caseId":  caseID,
			"orderID": o.Intent.ID,
			"status":  o.Status.String(),
			"reason":  reason,
		}, nil
	})
}

// --- Disputes ---

// getDisputes returns all dispute cases known to this session.
// Mercury.getDisputes() -> Promise<[dispute]>
func (b *jsBridge) getDisputes(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		b.mu.RLock()
		defer b.mu.RUnlock()
		out := []map[string]interface{}{}
		for _, dc := range b.disputes {
			out = append(out, b.marshalDispute(dc))
		}
		return out, nil
	})
}

// getDispute returns a single dispute by case ID.
// Mercury.getDispute(id) -> Promise<dispute | null>
func (b *jsBridge) getDispute(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getDispute: requires id")
		}
		id := args[0].String()
		b.mu.RLock()
		defer b.mu.RUnlock()
		dc, ok := b.disputes[id]
		if !ok {
			return nil, nil
		}
		return b.marshalDispute(dc), nil
	})
}

// marshalDispute converts an arbitration DisputeCase into a UI-friendly map.
// The arbitrator block is populated from the live ArbitratorProfile (Plutus
// fee + Mercury extension) when one is available; otherwise the field is
// emitted as null so the UI can render its own empty state instead of "—".
func (b *jsBridge) marshalDispute(dc *arbitration.DisputeCase) map[string]interface{} {
	out := map[string]interface{}{
		"id":         dc.ID,
		"orderId":    dc.OrderID,
		"reason":     dc.Reason,
		"status":     dc.Status.String(),
		"filedAt":    dc.FiledAt.Format(time.RFC3339),
		"filedBy":    hex.EncodeToString(dc.FiledBy),
		"evidence":   marshalEvidenceHashes(dc.EvidenceHashes),
		"timeline":   []interface{}{},
		"arbitrator": nil,
	}
	if len(dc.ArbitratorPubKey) == ed25519.PublicKeySize {
		mp, found := b.arbService.GetProfile(dc.ArbitratorPubKey)
		pp, ppFound := b.plutusArbReg.Get(dc.ArbitratorPubKey)
		if found && ppFound {
			out["arbitrator"] = marshalArbitrator(*mp, pp)
		} else {
			// Fall back to a minimal record with just the pubkey so the UI
			// can still link to the arbitrator's profile page.
			out["arbitrator"] = map[string]interface{}{
				"pubkey": hex.EncodeToString(dc.ArbitratorPubKey),
			}
		}
	}
	return out
}

// marshalEvidenceHashes renders the [][]byte evidence hashes as an array of
// hex strings — what the dispute detail UI expects.
func marshalEvidenceHashes(hashes [][]byte) []interface{} {
	out := make([]interface{}, len(hashes))
	for i, h := range hashes {
		out[i] = hex.EncodeToString(h)
	}
	return out
}

// --- Arbitrators ---

// getArbitrators returns all Mercury arbitrator profiles known to this
// session. Each entry is enriched with the Plutus profile fee + chain data
// so the UI can render fee, response time, and specialisation directly.
// Mercury.getArbitrators() -> Promise<[arbitrator]>
func (b *jsBridge) getArbitrators(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		// FindArbitrators with empty category/chainID returns every Mercury
		// profile that has a corresponding Plutus profile (verified identity).
		mercuryProfiles := b.arbService.FindArbitrators("", "")
		out := make([]map[string]interface{}, 0, len(mercuryProfiles))
		for _, mp := range mercuryProfiles {
			pp, ok := b.plutusArbReg.Get(mp.PlutusPubKey)
			if !ok {
				continue
			}
			out = append(out, marshalArbitrator(mp, pp))
		}
		return out, nil
	})
}

// submitEvidence appends signed evidence to a dispute case and anchors the
// SHA-256 hash of the payload on the case record. The evidence object accepts
// either {note, fileBytes?} or {description, files?} (the marketplace UI uses
// description+files; the prompt spec uses note+fileBytes).
// Mercury.submitEvidence(disputeId, payload) -> Promise<{hash, count}>
func (b *jsBridge) submitEvidence(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("submitEvidence: requires (disputeId, payload)")
		}
		disputeID := args[0].String()
		payload := args[1]

		var note string
		if v := payload.Get("note"); !v.IsUndefined() && !v.IsNull() {
			note = v.String()
		}
		if note == "" {
			if v := payload.Get("description"); !v.IsUndefined() && !v.IsNull() {
				note = v.String()
			}
		}

		// Concatenate note + every attached file's bytes into the canonical
		// evidence blob that gets hashed and anchored.
		buf := []byte(note)
		// fileBytes — single Uint8Array
		if v := payload.Get("fileBytes"); !v.IsUndefined() && !v.IsNull() && v.Length() > 0 {
			file := make([]byte, v.Length())
			js.CopyBytesToGo(file, v)
			buf = append(buf, file...)
		}
		// files — array of {name, bytes?} or strings (UI passes file names by
		// default; the marketplace uploader provides bytes when present).
		if v := payload.Get("files"); !v.IsUndefined() && !v.IsNull() {
			n := v.Length()
			for i := 0; i < n; i++ {
				fi := v.Index(i)
				if fi.Type() == js.TypeString {
					buf = append(buf, []byte(fi.String())...)
					continue
				}
				if name := fi.Get("name"); !name.IsUndefined() && !name.IsNull() {
					buf = append(buf, []byte(name.String())...)
				}
				if bytes := fi.Get("bytes"); !bytes.IsUndefined() && !bytes.IsNull() && bytes.Length() > 0 {
					file := make([]byte, bytes.Length())
					js.CopyBytesToGo(file, bytes)
					buf = append(buf, file...)
				}
			}
		}
		if len(buf) == 0 {
			return nil, fmt.Errorf("submitEvidence: payload is empty")
		}

		// Try the dispute manager first (real dispute lifecycle); fall back
		// to the in-memory disputes table populated by fileDispute() so the
		// marketplace demo flow still records evidence even when the case
		// hasn't been registered with the manager.
		if err := b.disputeMgr.SubmitEvidence(disputeID, buf); err != nil {
			b.mu.Lock()
			dc, ok := b.disputes[disputeID]
			if !ok {
				b.mu.Unlock()
				return nil, fmt.Errorf("submitEvidence: %w", err)
			}
			h := sha256.Sum256(buf)
			dc.EvidenceHashes = append(dc.EvidenceHashes, h[:])
			if dc.Status == arbitration.DisputeFiled {
				dc.Status = arbitration.DisputeEvidenceCollection
			}
			count := len(dc.EvidenceHashes)
			b.mu.Unlock()
			return map[string]interface{}{
				"hash":  hex.EncodeToString(h[:]),
				"count": count,
			}, nil
		}

		// Pull the updated case to report the new evidence count.
		dc, _ := b.disputeMgr.GetCase(disputeID)
		h := sha256.Sum256(buf)
		count := 0
		if dc != nil {
			count = len(dc.EvidenceHashes)
		}
		return map[string]interface{}{
			"hash":  hex.EncodeToString(h[:]),
			"count": count,
		}, nil
	})
}

// marshalArbitrator renders a combined Mercury+Plutus arbitrator profile in
// the shape the arbitration UI expects (id/pubkey/specialisation/fee/
// responseTime/rating/activeCases).
func marshalArbitrator(mp arbitration.MercuryArbitratorProfile, pp *plutusArb.ArbitratorProfile) map[string]interface{} {
	pubHex := hex.EncodeToString(mp.PlutusPubKey)
	specs := strings.Join(mp.Specializations, ", ")
	feeStr := fmt.Sprintf("%.2f%%", float64(pp.FeeBPS)/100.0)
	respStr := humanizeDuration(mp.ResponseTime)
	return map[string]interface{}{
		"id":             pubHex,
		"pubkey":         pubHex,
		"specialisation": specs,
		"fee":            feeStr,
		"feeBPS":         pp.FeeBPS,
		"responseTime":   respStr,
		"responseHours":  int(mp.ResponseTime / time.Hour),
		"languages":      mp.Languages,
		"activeCases":    mp.ActiveCases,
		"maxConcurrent":  mp.MaxConcurrent,
		"availability":   pp.Availability,
		"bio":            pp.Bio,
		"rating":         0, // composite rating populated by reputation overlay client-side
	}
}
