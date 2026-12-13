// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbmumford/diststore/onchain"
)

type releaseCounter struct{ released []string }

func (r *releaseCounter) ReleaseWeekly(_ context.Context, addr string) (string, error) {
	r.released = append(r.released, addr)
	return "0xtx", nil
}

// TestTheKeepersEscrowsSurviveARestartOnDisk: a keeper over the runtime's
// file store, built again after a restart, still releases the escrow's
// remaining weeks; a missing file is an empty list.
func TestTheKeepersEscrowsSurviveARestartOnDisk(t *testing.T) {
	store := jsonFileStore[onchain.KeptEscrow]{path: filepath.Join(t.TempDir(), "mesh", "pinning-keeper.json")}
	if kept, err := store.Load(); err != nil || len(kept) != 0 {
		t.Fatalf("missing file: %v, %v", kept, err)
	}
	start := time.Unix(1_800_000_000, 0)
	now := start.Add(7*24*time.Hour + onchain.KeeperGrace)
	rel := &releaseCounter{}
	first, err := onchain.NewKeeper(rel, func() time.Time { return now }, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Track("0xe1", start, 2); err != nil {
		t.Fatal(err)
	}
	first.Tick(context.Background())
	second, err := onchain.NewKeeper(rel, func() time.Time { return now.Add(7 * 24 * time.Hour) }, store)
	if err != nil {
		t.Fatal(err)
	}
	if second.Tick(context.Background()) != 1 || len(second.Tracked()) != 0 || len(rel.released) != 2 {
		t.Fatalf("after the restart: released %v, tracked %v", rel.released, second.Tracked())
	}
}

// TestFetchAndHoldConfirmsTheStoreKeepsTheContent: a fetched copy the store
// fails to keep, keeps under another CID, or does not report holding is an
// error; content already held is not fetched again.
func TestFetchAndHoldConfirmsTheStoreKeepsTheContent(t *testing.T) {
	held := map[string]bool{}
	has := func(_ context.Context, cid string) (bool, error) { return held[cid], nil }
	fetched := 0
	fetch := func(context.Context, string) ([]byte, error) { fetched++; return []byte("content"), nil }
	cases := []struct {
		name string
		put  func(context.Context, []byte) (string, error)
		want string
	}{
		{"store fails", func(context.Context, []byte) (string, error) { return "", errors.New("quota") }, "store"},
		{"other cid", func(context.Context, []byte) (string, error) { return "bafy-other", nil }, "stores as"},
		{"not kept", func(context.Context, []byte) (string, error) { return "bafy-1", nil }, "does not hold"},
	}
	for _, c := range cases {
		if err := fetchAndHold(context.Background(), "bafy-1", has, fetch, c.put); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	keep := func(_ context.Context, b []byte) (string, error) { held["bafy-1"] = true; return "bafy-1", nil }
	if err := fetchAndHold(context.Background(), "bafy-1", has, fetch, keep); err != nil {
		t.Fatal(err)
	}
	before := fetched
	if err := fetchAndHold(context.Background(), "bafy-1", has, fetch, keep); err != nil || fetched != before {
		t.Fatalf("held content fetched again: %v, %d fetches", err, fetched-before)
	}
}
