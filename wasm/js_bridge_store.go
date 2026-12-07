//go:build js && wasm

/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"syscall/js"
	"time"

	"github.com/bbmumford/mercury/discovery"
	"github.com/bbmumford/mercury/order"
	"github.com/bbmumford/mercury/store"
)

// --- Store operations ---

// createStore creates a new Mercury store.
// Mercury.createStore(nodeHandle, name) -> storeHandle
func (b *jsBridge) createStore(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("createStore: requires nodeHandle and name")
		}

		name := args[1].String()

		// Generate a fresh Ed25519 keypair for the store owner.
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, fmt.Errorf("createStore: generate key: %w", err)
		}

		cfg := store.StoreManagerConfig{
			OwnerPubKey:  pub,
			OwnerPrivKey: priv,
			Name:         name,
			NodeID:       store.StoreID(pub),
		}

		mgr := store.NewStoreManager(cfg)

		handle := b.nextStoreHandle.Add(1)

		b.mu.Lock()
		b.stores[handle] = &storeState{
			manager: mgr,
			privKey: priv,
		}
		b.mu.Unlock()

		return handle, nil
	})
}

// addListing adds a listing to a store.
// Mercury.addListing(storeHandle, listing) -> listingID
func (b *jsBridge) addListing(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("addListing: requires storeHandle and listing")
		}

		handle := int64(args[0].Float())

		b.mu.RLock()
		ss, ok := b.stores[handle]
		b.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("addListing: unknown store handle %d", handle)
		}

		listingJS := args[1]

		// Generate a listing ID if not provided.
		listingID := ""
		if v := listingJS.Get("id"); !v.IsUndefined() && !v.IsNull() {
			listingID = v.String()
		}
		if listingID == "" {
			var err error
			listingID, err = generateListingID()
			if err != nil {
				return nil, fmt.Errorf("addListing: %w", err)
			}
		}

		listing := &store.Listing{
			ID:      listingID,
			StoreID: ss.manager.StoreID(),
			Active:  true,
		}

		if v := listingJS.Get("title"); !v.IsUndefined() {
			listing.Title = v.String()
		}
		if v := listingJS.Get("description"); !v.IsUndefined() {
			listing.Description = v.String()
		}
		if v := listingJS.Get("price"); !v.IsUndefined() {
			listing.Price = uint64(v.Float())
		}
		if v := listingJS.Get("currency"); !v.IsUndefined() {
			listing.Currency = v.String()
		}
		if v := listingJS.Get("category"); !v.IsUndefined() {
			listing.Category = v.String()
		}
		if v := listingJS.Get("digital"); !v.IsUndefined() {
			listing.Digital = v.Bool()
		}
		if v := listingJS.Get("digitalCid"); !v.IsUndefined() {
			listing.DigitalCID = v.String()
		}
		if v := listingJS.Get("images"); !v.IsUndefined() && !v.IsNull() {
			imgs := make([]string, v.Length())
			for i := range imgs {
				imgs[i] = v.Index(i).String()
			}
			listing.Images = imgs
		}
		if v := listingJS.Get("keywords"); !v.IsUndefined() && !v.IsNull() {
			kws := make([]string, v.Length())
			for i := range kws {
				kws[i] = v.Index(i).String()
			}
			listing.Keywords = kws
		}
		if v := listingJS.Get("variants"); !v.IsUndefined() && !v.IsNull() {
			n := v.Length()
			variants := make([]store.Variant, 0, n)
			for i := 0; i < n; i++ {
				vi := v.Index(i)
				// Accept either plain strings or {name, value, priceModifier} objects.
				if vi.Type() == js.TypeString {
					variants = append(variants, store.Variant{Name: "option", Value: vi.String()})
					continue
				}
				variant := store.Variant{}
				if nv := vi.Get("name"); !nv.IsUndefined() && !nv.IsNull() {
					variant.Name = nv.String()
				}
				if vv := vi.Get("value"); !vv.IsUndefined() && !vv.IsNull() {
					variant.Value = vv.String()
				}
				if pm := vi.Get("priceModifier"); !pm.IsUndefined() && !pm.IsNull() {
					variant.PriceModifier = int64(pm.Float())
				}
				variants = append(variants, variant)
			}
			listing.Variants = variants
		}
		if v := listingJS.Get("shippingOptions"); !v.IsUndefined() && !v.IsNull() {
			n := v.Length()
			opts := make([]store.ShippingOption, 0, n)
			for i := 0; i < n; i++ {
				si := v.Index(i)
				opt := store.ShippingOption{}
				if nv := si.Get("name"); !nv.IsUndefined() && !nv.IsNull() {
					opt.Name = nv.String()
				}
				if pv := si.Get("price"); !pv.IsUndefined() && !pv.IsNull() {
					opt.Price = uint64(pv.Float())
				}
				if ev := si.Get("estDays"); !ev.IsUndefined() && !ev.IsNull() {
					opt.EstDays = ev.Int()
				}
				opts = append(opts, opt)
			}
			listing.ShippingOpts = opts
		}

		if err := ss.manager.AddListing(listing); err != nil {
			return nil, fmt.Errorf("addListing: %w", err)
		}

		// Index for search.
		b.searchIdx.Add(discovery.SearchEntry{
			ListingID:   listing.ID,
			Title:       listing.Title,
			Description: listing.Description,
			Category:    listing.Category,
			Price:       listing.Price,
			SellerID:    listing.StoreID,
			Keywords:    listing.Keywords,
			UpdatedAt:   time.Now(),
		})

		return listingID, nil
	})
}

// removeListing removes a listing from a store.
// Mercury.removeListing(storeHandle, listingID)
func (b *jsBridge) removeListing(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("removeListing: requires storeHandle and listingID")
		}

		handle := int64(args[0].Float())
		listingID := args[1].String()

		b.mu.RLock()
		ss, ok := b.stores[handle]
		b.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("removeListing: unknown store handle %d", handle)
		}

		if err := ss.manager.RemoveListing(listingID); err != nil {
			return nil, fmt.Errorf("removeListing: %w", err)
		}

		// Remove from search index.
		b.searchIdx.Remove(listingID)

		return nil, nil
	})
}

// getStore returns the store root data as JSON.
// Mercury.getStore(storeHandle) -> storeRoot
func (b *jsBridge) getStore(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("getStore: requires storeHandle")
		}

		handle := int64(args[0].Float())

		b.mu.RLock()
		ss, ok := b.stores[handle]
		b.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("getStore: unknown store handle %d", handle)
		}

		// Publish to get the latest signed root.
		root, err := ss.manager.Publish()
		if err != nil {
			return nil, fmt.Errorf("getStore: %w", err)
		}

		listings := ss.manager.AllListings()

		data, err := json.Marshal(map[string]interface{}{
			"storeId":      ss.manager.StoreID(),
			"name":         root.Name,
			"description":  root.Description,
			"categories":   root.Categories,
			"version":      root.Version,
			"merkleRoot":   hex.EncodeToString(root.MerkleRoot),
			"listingCount": len(listings),
			"listings":     marshalListings(listings),
		})
		if err != nil {
			return nil, fmt.Errorf("getStore: marshal: %w", err)
		}

		return string(data), nil
	})
}

// --- Order operations ---

// createOrder creates a new order.
// Mercury.createOrder(params) -> orderHandle
func (b *jsBridge) createOrder(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 || args[0].IsNull() || args[0].IsUndefined() {
			return nil, fmt.Errorf("createOrder: requires params")
		}

		p := args[0]
		orderID := ""
		if v := p.Get("id"); !v.IsUndefined() && !v.IsNull() {
			orderID = v.String()
		}
		if orderID == "" {
			var err error
			orderID, err = generateOrderID()
			if err != nil {
				return nil, fmt.Errorf("createOrder: %w", err)
			}
		}

		// Build an OrderIntent from JS parameters.
		intent := order.OrderIntent{
			ID:          orderID,
			BuyerPubKey: b.identityPub,
			Timestamp:   time.Now(),
		}
		if v := p.Get("sellerPubKey"); !v.IsUndefined() && !v.IsNull() {
			sellerPub, err := hex.DecodeString(v.String())
			if err != nil {
				return nil, fmt.Errorf("createOrder: invalid sellerPubKey hex: %w", err)
			}
			intent.SellerPubKey = sellerPub
		}
		if v := p.Get("listingId"); !v.IsUndefined() && !v.IsNull() {
			intent.ListingID = v.String()
		}
		if v := p.Get("variantId"); !v.IsUndefined() && !v.IsNull() {
			intent.VariantID = v.String()
		}
		if v := p.Get("quantity"); !v.IsUndefined() && !v.IsNull() {
			intent.Quantity = v.Int()
		}
		if v := p.Get("totalPrice"); !v.IsUndefined() && !v.IsNull() {
			intent.TotalPrice = uint64(v.Float())
		}
		if v := p.Get("currency"); !v.IsUndefined() && !v.IsNull() {
			intent.Currency = v.String()
		}
		if v := p.Get("chainId"); !v.IsUndefined() && !v.IsNull() {
			intent.ChainID = v.String()
		}
		if v := p.Get("memo"); !v.IsUndefined() && !v.IsNull() {
			intent.Memo = v.String()
		}

		// Sign the intent with the bridge identity key.
		if err := order.SignOrderIntent(&intent, b.identityPriv); err != nil {
			return nil, fmt.Errorf("createOrder: sign intent: %w", err)
		}

		// Register with the real OrderManager so subsequent operations work.
		createdOrder, err := b.orderMgr.CreateOrder(intent)
		if err != nil {
			return nil, fmt.Errorf("createOrder: %w", err)
		}

		handle := b.nextOrderHandle.Add(1)

		b.mu.Lock()
		b.orders[handle] = &orderState{
			orderID:     createdOrder.Intent.ID,
			storeHandle: -1,
			intent:      nil,
		}
		b.mu.Unlock()

		return handle, nil
	})
}

// acceptOrder marks an order as accepted.
// Mercury.acceptOrder(orderHandle)
func (b *jsBridge) acceptOrder(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("acceptOrder: requires orderHandle")
		}

		handle := int64(args[0].Float())

		b.mu.RLock()
		os, ok := b.orders[handle]
		b.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("acceptOrder: unknown order handle %d", handle)
		}

		// Bridge flow: create -> fund -> accept (simplified for browser).
		// MarkFunded transitions Pending -> Funded before we can accept.
		if _, err := b.orderMgr.MarkFunded(os.orderID); err != nil {
			return nil, fmt.Errorf("acceptOrder: mark funded: %w", err)
		}

		// Transition order through the state machine: Funded -> Accepted.
		fc := order.FulfillmentCommitment{
			OrderID:      os.orderID,
			SellerPubKey: b.identityPub,
			EstDelivery:  time.Now().Add(7 * 24 * time.Hour),
			Timestamp:    time.Now(),
		}
		if err := order.SignFulfillment(&fc, b.identityPriv); err != nil {
			return nil, fmt.Errorf("acceptOrder: sign fulfillment: %w", err)
		}

		o, err := b.orderMgr.AcceptOrder(os.orderID, fc)
		if err != nil {
			return nil, fmt.Errorf("acceptOrder: %w", err)
		}

		return map[string]interface{}{
			"orderID": o.Intent.ID,
			"status":  o.Status.String(),
		}, nil
	})
}

// completeOrder marks an order as completed.
// Mercury.completeOrder(orderHandle)
func (b *jsBridge) completeOrder(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("completeOrder: requires orderHandle")
		}

		handle := int64(args[0].Float())

		b.mu.RLock()
		os, ok := b.orders[handle]
		b.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("completeOrder: unknown order handle %d", handle)
		}

		o, err := b.orderMgr.Complete(os.orderID)
		if err != nil {
			return nil, fmt.Errorf("completeOrder: %w", err)
		}

		return map[string]interface{}{
			"orderID": o.Intent.ID,
			"status":  o.Status.String(),
		}, nil
	})
}

// disputeOrder files a dispute on an order.
// Mercury.disputeOrder(orderHandle, reason, evidence)
func (b *jsBridge) disputeOrder(this js.Value, args []js.Value) interface{} {
	return promiseWrapper(func() (interface{}, error) {
		if len(args) < 3 {
			return nil, fmt.Errorf("disputeOrder: requires orderHandle, reason, and evidence")
		}

		handle := int64(args[0].Float())
		reason := args[1].String()
		evidence := args[2].String()

		b.mu.RLock()
		os, ok := b.orders[handle]
		b.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("disputeOrder: unknown order handle %d", handle)
		}

		o, err := b.orderMgr.Dispute(os.orderID, reason)
		if err != nil {
			return nil, fmt.Errorf("disputeOrder: %w", err)
		}

		return map[string]interface{}{
			"orderID":  o.Intent.ID,
			"status":   o.Status.String(),
			"reason":   reason,
			"evidence": evidence,
		}, nil
	})
}
