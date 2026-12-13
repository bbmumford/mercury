// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

package mesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// jsonFileStore keeps a list of T as one JSON file under the runtime's data
// directory: paid pinning's keeper (onchain.KeeperStore) and replicator work
// (onchain.PinJournal) survive a restart through it. Save writes a temporary
// file beside the list and renames it over the list, so a crash mid-write
// leaves the previous list. A missing file is an empty list.
type jsonFileStore[T any] struct{ path string }

func (s jsonFileStore[T]) Load() ([]T, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []T
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("mesh: read %s: %w", s.path, err)
	}
	return out, nil
}

func (s jsonFileStore[T]) Save(v []T) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
