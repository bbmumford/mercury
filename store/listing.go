/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"errors"
	"fmt"
	"time"
)

// Listing represents a single item for sale in a store.
type Listing struct {
	ID           string
	StoreID      string // hex-encoded store owner pubkey hash
	Title        string
	Description  string
	Category     string // dot-separated category path (e.g. "electronics.phones")
	Price        uint64 // in smallest currency unit (e.g., cents)
	Currency     string
	Images       []string // content-addressed CIDs
	Keywords     []string // search keywords
	SellerID     string   // seller identity
	Variants     []Variant
	ShippingOpts []ShippingOption
	Digital      bool
	DigitalCID   string // CID of digital content (encrypted)
	// Pinning is the seller's paid-pinning terms for DigitalCID; zero
	// fields take the platform defaults (PinTerms.Resolve). Kept in the
	// store's state, not in the listing's public form (ListingProto).
	Pinning   PinTerms
	Active    bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Variant represents a product variant (e.g., size=Large with a price modifier).
type Variant struct {
	Name          string
	Value         string
	PriceModifier int64
}

// ShippingOption represents a shipping method with price and estimated delivery.
type ShippingOption struct {
	Name    string
	Price   uint64
	EstDays int
}

// PinTerms are a digital-goods listing's paid-pinning terms: how many
// replicators each hold a copy of its content, for how many weeks, and
// what each copy earns over the whole term in the payment token's smallest
// unit. A zero field takes the platform default.
type PinTerms struct {
	Copies     int
	Weeks      int
	FeePerCopy uint64
}

// The platform's pinning defaults for a listing that sets no terms, and the
// bounds on terms a seller sets. The fee defaults to a rate per MB-week
// with a floor per copy-week, so a small file still pays a replicator
// enough to bond and answer challenges, and a large one pays for its size.
const (
	DefaultPinCopies         = 3
	DefaultPinWeeks          = 4
	MinPinWeeks              = 1
	MaxPinCopies             = 32
	DefaultPinFeePerMBWeek   = 250
	DefaultPinMinFeePerWeek  = 100_000
	pinBytesPerMB            = 1_000_000
	errPinTermsCopiesMessage = "store: pin copies must be between 1 and %d"
)

// ErrPinWeeks: a listing set a duration under one week.
var ErrPinWeeks = errors.New("store: pin duration must be at least one week")

// Resolve returns t with each zero field set to the platform default for
// content of sizeBytes, and refuses copies outside [1, MaxPinCopies] or a
// duration under MinPinWeeks.
func (t PinTerms) Resolve(sizeBytes int64) (PinTerms, error) {
	if t.Copies == 0 {
		t.Copies = DefaultPinCopies
	}
	if t.Weeks == 0 {
		t.Weeks = DefaultPinWeeks
	}
	if t.Copies < 1 || t.Copies > MaxPinCopies {
		return PinTerms{}, fmt.Errorf(errPinTermsCopiesMessage, MaxPinCopies)
	}
	if t.Weeks < MinPinWeeks {
		return PinTerms{}, ErrPinWeeks
	}
	if t.FeePerCopy == 0 {
		mb := uint64((sizeBytes + pinBytesPerMB - 1) / pinBytesPerMB)
		perWeek := mb * DefaultPinFeePerMBWeek
		if perWeek < DefaultPinMinFeePerWeek {
			perWeek = DefaultPinMinFeePerWeek
		}
		t.FeePerCopy = perWeek * uint64(t.Weeks)
	}
	return t, nil
}
