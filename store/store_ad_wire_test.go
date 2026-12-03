/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */
package store

import (
	"bytes"
	"testing"

	pb "github.com/bbmumford/mercury/store/proto"
	"google.golang.org/protobuf/proto"
)

// A store ad is read only in the envelope marshalStoreAd writes: the envelope
// round-trips with its addresses, and a bare protobuf StoreAdProto, or an
// envelope with no core, is refused as malformed.
func TestUnmarshalStoreAdReadsOnlyTheEnvelope(t *testing.T) {
	ad := &StoreAd{
		OwnerPubKey: []byte("owner"),
		Name:        "shop",
		Version:     7,
		Signature:   []byte("sig"),
		Addresses:   []string{"/ip4/192.0.2.1/udp/4242"},
	}
	data, err := marshalStoreAd(ad)
	if err != nil {
		t.Fatalf("marshalStoreAd: %v", err)
	}
	got, err := unmarshalStoreAd(data)
	if err != nil {
		t.Fatalf("unmarshalStoreAd of the envelope: %v", err)
	}
	if got.Name != ad.Name || got.Version != ad.Version || !bytes.Equal(got.OwnerPubKey, ad.OwnerPubKey) ||
		len(got.Addresses) != 1 || got.Addresses[0] != ad.Addresses[0] {
		t.Fatalf("envelope round trip = %+v, want %+v", got, ad)
	}

	bare, err := proto.Marshal(&pb.StoreAdProto{OwnerPubKey: ad.OwnerPubKey, Name: ad.Name, Version: ad.Version, Signature: ad.Signature})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if got, err := unmarshalStoreAd(bare); err == nil {
		t.Fatalf("a bare StoreAdProto was read as %+v; want it refused", got)
	}
	if got, err := unmarshalStoreAd([]byte(`{"addresses":["/ip4/192.0.2.1/udp/4242"]}`)); err == nil {
		t.Fatalf("an envelope with no core was read as %+v; want it refused", got)
	}
}
