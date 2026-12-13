/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package store

import (
	"errors"
	"testing"
)

// TestPinTermsResolveFillsDefaultsAndRefusesBadTerms: unset fields take the
// platform defaults (the fee from the size, never under the weekly floor);
// set fields stand; copies outside [1, MaxPinCopies] and a duration under one
// week are refused.
func TestPinTermsResolveFillsDefaultsAndRefusesBadTerms(t *testing.T) {
	cases := []struct {
		name  string
		terms PinTerms
		size  int64
		want  PinTerms
	}{
		{"small file takes the floor", PinTerms{}, 5 << 20, PinTerms{Copies: 3, Weeks: 4, FeePerCopy: 4 * DefaultPinMinFeePerWeek}},
		{"large file pays its size", PinTerms{}, 1_000_000_000, PinTerms{Copies: 3, Weeks: 4, FeePerCopy: 4 * 1000 * DefaultPinFeePerMBWeek}},
		{"part of a MB counts whole", PinTerms{}, 500_000_001, PinTerms{Copies: 3, Weeks: 4, FeePerCopy: 4 * 501 * DefaultPinFeePerMBWeek}},
		{"seller's terms stand", PinTerms{Copies: 5, Weeks: 1, FeePerCopy: 7}, 5 << 20, PinTerms{Copies: 5, Weeks: 1, FeePerCopy: 7}},
		{"fee follows the seller's weeks", PinTerms{Weeks: 10}, 5 << 20, PinTerms{Copies: 3, Weeks: 10, FeePerCopy: 10 * DefaultPinMinFeePerWeek}},
	}
	for _, c := range cases {
		got, err := c.terms.Resolve(c.size)
		if err != nil || got != c.want {
			t.Fatalf("%s: %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
	if _, err := (PinTerms{Weeks: -1}).Resolve(1); !errors.Is(err, ErrPinWeeks) {
		t.Fatalf("a duration under a week: %v", err)
	}
	for _, copies := range []int{-1, MaxPinCopies + 1} {
		if _, err := (PinTerms{Copies: copies}).Resolve(1); err == nil {
			t.Fatalf("%d copies were accepted", copies)
		}
	}
}

// TestAListingKeepsItsPinTerms: the store keeps a listing's terms through
// add, read and update.
func TestAListingKeepsItsPinTerms(t *testing.T) {
	sm := testStoreManager(t)
	l := &Listing{ID: "l-1", Title: "Album", Digital: true, DigitalCID: "bafy", Pinning: PinTerms{Copies: 2, Weeks: 6}}
	if err := sm.AddListing(l); err != nil {
		t.Fatal(err)
	}
	got, err := sm.GetListing("l-1")
	if err != nil || got.Pinning != (PinTerms{Copies: 2, Weeks: 6}) {
		t.Fatalf("read back %+v, %v", got, err)
	}
	if err := sm.UpdateListing(&Listing{ID: "l-1", Title: "Album", Pinning: PinTerms{Copies: 4, Weeks: 6, FeePerCopy: 9}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := sm.GetListing("l-1"); got.Pinning != (PinTerms{Copies: 4, Weeks: 6, FeePerCopy: 9}) {
		t.Fatalf("after update %+v", got.Pinning)
	}
}
