//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"encoding/hex"
	"fmt"
	"strings"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/discovery"
	"github.com/bbmumford/mercury/order"
	"github.com/bbmumford/mercury/store"
)

// --- Listings / browse ---

// getListings returns all indexed listings, optionally filtered by category.
// Mercury.getListings(categoryId?) -> Promise<[listing]>
func (b *jsBridge) getListings(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		var cat string
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			cat = args[0].String()
		}
		var entries []discovery.SearchEntry
		if cat != "" {
			entries = b.searchIdx.ByCategory(cat)
		} else {
			entries = b.searchIdx.Search("", 500)
		}
		return marshalSearchEntries(entries), nil
	})
}

// getListing returns a single listing by ID (searches all local stores).
// Mercury.getListing(id) -> Promise<listing | null>
func (b *jsBridge) getListing(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getListing: requires id")
		}
		id := args[0].String()
		b.mu.RLock()
		defer b.mu.RUnlock()
		for _, ss := range b.stores {
			l, err := ss.manager.GetListing(id)
			if err == nil && l != nil {
				return marshalListingFull(l), nil
			}
		}
		return nil, nil
	})
}

// getCategories returns the category taxonomy with counts computed from the
// current search index. The seed taxonomy matches what the UI expects so the
// home / browse pages render consistently even when no listings exist yet.
// Mercury.getCategories() -> Promise<[{id, name, icon, count}]>
func (b *jsBridge) getCategories(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		counts := map[string]int{}
		for _, e := range b.searchIdx.Search("", 10000) {
			if e.Category != "" {
				counts[e.Category]++
			}
		}
		seen := map[string]bool{}
		out := []map[string]interface{}{}
		add := func(id, name, icon string) {
			if seen[id] {
				return
			}
			seen[id] = true
			out = append(out, map[string]interface{}{
				"id":    id,
				"name":  name,
				"icon":  icon,
				"count": counts[id],
			})
		}
		add("electronics", "Electronics", "\U0001F4F1")
		add("art", "Art & Collectibles", "\U0001F3A8")
		add("services", "Services", "\U0001F6E0")
		add("fashion", "Fashion", "\U0001F45F")
		add("books", "Books", "\U0001F4DA")
		add("home", "Home & Garden", "\U0001F3E1")
		add("digital", "Digital Goods", "\U0001F4BE")
		add("other", "Other", "\U0001F4E6")
		for cat := range counts {
			if !seen[cat] {
				add(cat, cat, "\U0001F4E6")
			}
		}
		return out, nil
	})
}

// --- Orders ---

// getOrders returns all orders the current identity is party to.
// Mercury.getOrders() -> Promise<[order]>
func (b *jsBridge) getOrders(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		orders := b.orderMgr.List()
		me := b.identityPub
		out := []map[string]interface{}{}
		for _, o := range orders {
			role := ""
			if ed25519PubEqual(o.Intent.BuyerPubKey, me) {
				role = "buyer"
			} else if ed25519PubEqual(o.Intent.SellerPubKey, me) {
				role = "seller"
			}
			out = append(out, marshalOrder(o, role))
		}
		return out, nil
	})
}

// getOrder returns a single order with a timeline derived from its history.
// Mercury.getOrder(id) -> Promise<order | null>
func (b *jsBridge) getOrder(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getOrder: requires id")
		}
		id := args[0].String()
		o, err := b.orderMgr.Get(id)
		if err != nil {
			return nil, nil
		}
		me := b.identityPub
		role := ""
		if ed25519PubEqual(o.Intent.BuyerPubKey, me) {
			role = "buyer"
		} else if ed25519PubEqual(o.Intent.SellerPubKey, me) {
			role = "seller"
		}
		return marshalOrder(o, role), nil
	})
}

// confirmReceipt marks an order as completed (buyer received goods). If the
// order is still in Accepted, transitions through Fulfilled first so the
// demo flow can complete without the seller manually marking it fulfilled.
// Mercury.confirmReceipt(orderId) -> Promise<{orderID, status}>
func (b *jsBridge) confirmReceipt(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("confirmReceipt: requires orderId")
		}
		id := args[0].String()
		o, err := b.orderMgr.Get(id)
		if err != nil {
			return nil, fmt.Errorf("confirmReceipt: %w", err)
		}
		if o.Status == order.OrderAccepted {
			_, _ = b.orderMgr.MarkFulfilled(id)
		}
		completed, err := b.orderMgr.Complete(id)
		if err != nil {
			return nil, fmt.Errorf("confirmReceipt: %w", err)
		}
		return map[string]interface{}{
			"orderID": completed.Intent.ID,
			"status":  completed.Status.String(),
		}, nil
	})
}

// marshalListingFull returns a listing in the full shape the UI expects
// for a listing detail page.
func marshalListingFull(l *store.Listing) map[string]interface{} {
	variants := make([]string, 0, len(l.Variants))
	for _, v := range l.Variants {
		variants = append(variants, v.Value)
	}
	shipping := make([]map[string]interface{}, 0, len(l.ShippingOpts))
	for _, s := range l.ShippingOpts {
		shipping = append(shipping, map[string]interface{}{
			"name":    s.Name,
			"price":   s.Price,
			"estDays": s.EstDays,
		})
	}
	return map[string]interface{}{
		"id":           l.ID,
		"title":        l.Title,
		"description":  l.Description,
		"price":        formatPrice(l.Price, l.Currency),
		"priceRaw":     l.Price,
		"priceUsd":     "",
		"currency":     l.Currency,
		"category":     l.Category,
		"images":       l.Images,
		"digital":      l.Digital,
		"digitalCid":   l.DigitalCID,
		"seller":       l.StoreID,
		"sellerName":   shortHex(l.StoreID),
		"rating":       0,
		"reviews":      0,
		"stock":        1,
		"variants":     variants,
		"shippingOpts": shipping,
		"createdAt":    l.CreatedAt.Format(time.RFC3339),
		"updatedAt":    l.UpdatedAt.Format(time.RFC3339),
	}
}

// marshalSearchEntries converts discovery search entries into listing cards.
func marshalSearchEntries(entries []discovery.SearchEntry) []map[string]interface{} {
	out := make([]map[string]interface{}, len(entries))
	for i, e := range entries {
		out[i] = map[string]interface{}{
			"id":         e.ListingID,
			"title":      e.Title,
			"price":      formatPrice(e.Price, ""),
			"priceRaw":   e.Price,
			"category":   e.Category,
			"seller":     e.SellerID,
			"sellerName": shortHex(e.SellerID),
			"rating":     0,
			"reviews":    0,
		}
	}
	return out
}

// marshalOrder converts an Order into the shape the orders UI expects,
// including a timeline built from the Order's state transition history.
func marshalOrder(o *order.Order, role string) map[string]interface{} {
	timeline := make([]map[string]interface{}, 0, len(o.History)+1)
	timeline = append(timeline, map[string]interface{}{
		"step": "Created",
		"time": o.CreatedAt.Format(time.RFC3339),
		"done": true,
	})
	for _, h := range o.History {
		timeline = append(timeline, map[string]interface{}{
			"step": h.To.String(),
			"time": h.Timestamp.Format(time.RFC3339),
			"done": true,
		})
	}
	return map[string]interface{}{
		"id":           o.Intent.ID,
		"listingId":    o.Intent.ListingID,
		"listingTitle": o.Intent.ListingID,
		"status":       strings.ToLower(o.Status.String()),
		"role":         role,
		"buyer":        hex.EncodeToString(o.Intent.BuyerPubKey),
		"seller":       hex.EncodeToString(o.Intent.SellerPubKey),
		"sellerName":   shortHex(hex.EncodeToString(o.Intent.SellerPubKey)),
		"price":        formatPrice(o.Intent.TotalPrice, o.Intent.Currency),
		"priceRaw":     o.Intent.TotalPrice,
		"currency":     o.Intent.Currency,
		"variant":      o.Intent.VariantID,
		"quantity":     o.Intent.Quantity,
		"createdAt":    o.CreatedAt.Format(time.RFC3339),
		"updatedAt":    o.UpdatedAt.Format(time.RFC3339),
		"timeline":     timeline,
	}
}

// --- Listings: per-user / per-seller ---

// getMyListings returns every listing owned by the current authenticated
// identity across every store the bridge has created locally.
// Mercury.getMyListings() -> Promise<[listing]>
func (b *jsBridge) getMyListings(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		me := b.identityPub
		b.mu.RLock()
		defer b.mu.RUnlock()
		out := []map[string]interface{}{}
		for _, ss := range b.stores {
			if !ed25519PubEqual(ss.manager.OwnerPubKey(), me) {
				continue
			}
			for _, l := range ss.manager.AllListings() {
				out = append(out, marshalListingFull(l))
			}
		}
		return out, nil
	})
}

// getSellerListings returns listings belonging to a specific seller pubkey,
// found by walking every locally-known store and matching ownership.
// Mercury.getSellerListings(pubkey) -> Promise<[listing]>
func (b *jsBridge) getSellerListings(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getSellerListings: requires pubkey")
		}
		pubHex := args[0].String()
		pub, err := hex.DecodeString(pubHex)
		if err != nil {
			return nil, fmt.Errorf("getSellerListings: invalid pubkey hex: %w", err)
		}
		b.mu.RLock()
		defer b.mu.RUnlock()
		out := []map[string]interface{}{}
		for _, ss := range b.stores {
			if !ed25519PubEqual(ss.manager.OwnerPubKey(), pub) {
				continue
			}
			for _, l := range ss.manager.AllListings() {
				out = append(out, marshalListingFull(l))
			}
		}
		return out, nil
	})
}
