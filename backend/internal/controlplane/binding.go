// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"

	"github.com/fuseone/api-gateway/internal/repository"
)

// CapabilityServiceBinding is what a data plane tells, in its WatchRequest,
// when it serves a consumer carrying the _fuseone_service label on that
// service's routes alone.
const CapabilityServiceBinding = "consumer-service-binding"

// Snapshot is an environment's configuration as the hub hands it out.
type Snapshot struct {
	repository.ConfigSnapshot
}

func newSnapshot(s repository.ConfigSnapshot) Snapshot { return Snapshot{ConfigSnapshot: s} }

// Config is the configuration a stream gets.
func (s Snapshot) Config(bindings bool) (json.RawMessage, error) { return s.JSON, nil }
