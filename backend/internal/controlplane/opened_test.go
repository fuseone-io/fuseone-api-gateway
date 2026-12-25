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

func (f fixedSnapshots) SnapshotSince(_ context.Context, _ uuid.UUID, known int64) (repository.ConfigSnapshot, bool, error) {
	if f.Revision <= known {
		return repository.ConfigSnapshot{Revision: f.Revision}, false, nil
	}
	return repository.ConfigSnapshot(f), true, nil
}

// A revision already known is not opened again: nothing to open, nothing
// to warn of.
func TestAKnownRevisionIsNotOpenedAgain(t *testing.T) {
	src := fixedSnapshots{Revision: 4, JSON: json.RawMessage(
		`{"ssls":[{"id":"b","cert":"C","key":"` + sealing.Prefix + `zz"}]}`)}
	var warned []string
	snap, changed, err := Opened(src, sealing.New("k"), func(m string) { warned = append(warned, m) }).
		SnapshotSince(context.Background(), uuid.New(), 4)
	if err != nil || changed || snap.Revision != 4 || snap.JSON != nil || len(warned) != 0 {
		t.Fatalf("%v %v %s %v", changed, err, snap.JSON, warned)
	}
}

func TestOpenedSnapshotsCarryPlainKeys(t *testing.T) {
	s := sealing.New("k")
	sealed, _ := s.Seal("PRIVATE")
	src := fixedSnapshots{Revision: 4, JSON: json.RawMessage(
		`{"routes":[],"ssls":[{"id":"a","cert":"C","key":"` + sealed + `"},{"id":"b","cert":"C","key":"` + sealing.Prefix + `zz"}]}`)}
	var warned []string
	snap, _, err := Opened(src, s, func(m string) { warned = append(warned, m) }).SnapshotSince(context.Background(), uuid.New(), -1)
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
	snap, _, _ := Opened(src, nil, func(m string) { warned = append(warned, m) }).SnapshotSince(context.Background(), uuid.New(), -1)
	if strings.Contains(string(snap.JSON), sealing.Prefix) || len(warned) != 1 {
		t.Fatalf("snapshot %s, warned %v", snap.JSON, warned)
	}
}

func TestOpenedDropsTheManagerIfOnlyItsSessionTokenCannotBeOpened(t *testing.T) {
	current := sealing.New("current-test-key")
	good, err := current.Seal("fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	old, err := sealing.New("retired-test-key").Seal("fixture-session")
	if err != nil {
		t.Fatal(err)
	}
	src := fixedSnapshots{Revision: 8, JSON: json.RawMessage(
		`{"secrets":[{"id":"aws/temporary","secret_access_key":"` + good + `","session_token":"` + old +
			`"},{"id":"vault/ok","token":"$env://VAULT_TOKEN"}]}`)}
	var warnings []string
	snap, changed, err := Opened(src, current, func(w string) { warnings = append(warnings, w) }).
		SnapshotSince(context.Background(), uuid.New(), -1)
	if err != nil || !changed || snap.Revision != 8 {
		t.Fatalf("revision %d, changed=%v, err=%v", snap.Revision, changed, err)
	}
	var got struct {
		Secrets []struct{ ID string }
	}
	if err := json.Unmarshal(snap.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "aws/temporary: session_token") {
		t.Fatalf("missing credential diagnostic, got %d warnings", len(warnings))
	}
	if len(got.Secrets) != 1 || got.Secrets[0].ID != "vault/ok" {
		t.Fatalf("expected only vault/ok, got %v", got.Secrets)
	}
}
