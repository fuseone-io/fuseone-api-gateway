// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

type fixedSnapshots repository.ConfigSnapshot

func (f fixedSnapshots) Snapshot(context.Context, uuid.UUID) (repository.ConfigSnapshot, error) {
	return repository.ConfigSnapshot(f), nil
}

func TestOpenedSnapshotsCarryPlainKeys(t *testing.T) {
	s := sealing.New("k")
	sealed, _ := s.Seal("PRIVATE")
	src := fixedSnapshots{Revision: 4, JSON: json.RawMessage(
		`{"routes":[],"ssls":[{"id":"a","cert":"C","key":"` + sealed + `"},{"id":"b","cert":"C","key":"` + sealing.Prefix + `zz"}]}`)}
	var warned []string
	snap, err := Opened(src, s, func(m string) { warned = append(warned, m) }).Snapshot(context.Background(), uuid.New())
	if err != nil || snap.Revision != 4 {
		t.Fatalf("%v %v", snap, err)
	}
	if !strings.Contains(string(snap.JSON), `"key":"PRIVATE"`) || strings.Contains(string(snap.JSON), sealing.Prefix) {
		t.Fatalf("snapshot %s", snap.JSON)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "ssl b") {
		t.Fatalf("warned %v", warned)
	}
}

func TestWithoutAKeySealedKeysAreDropped(t *testing.T) {
	src := fixedSnapshots{Revision: 1, JSON: json.RawMessage(
		`{"ssls":[{"id":"a","cert":"C","key":"` + sealing.Prefix + `zz"}]}`)}
	var warned []string
	snap, _ := Opened(src, nil, func(m string) { warned = append(warned, m) }).Snapshot(context.Background(), uuid.New())
	if strings.Contains(string(snap.JSON), sealing.Prefix) || len(warned) != 1 {
		t.Fatalf("snapshot %s, warned %v", snap.JSON, warned)
	}
}
