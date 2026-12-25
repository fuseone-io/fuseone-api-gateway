// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// ConfigReplacer replaces an environment's whole gateway configuration.
type ConfigReplacer interface {
	ReplaceAll(ctx context.Context, env uuid.UUID, all map[string]map[string]json.RawMessage) (int64, error)
	Get(ctx context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error)
}

// ImportGatewayConfig copies every gateway resource of the APISIX behind
// `client` into `store` for `env`, as one revision: the first migration of an
// environment, and a resync if a write-through ever failed. Kinds absent from
// APISIX are emptied; certificates keep their recorded (sealed) keys. Returns the revision and the count per kind.
func ImportGatewayConfig(ctx context.Context, client *APISIXClient, store ConfigReplacer, env uuid.UUID) (int64, map[string]int, error) {
	all := make(map[string]map[string]json.RawMessage, len(repository.ConfigKinds))
	counts := make(map[string]int, len(repository.ConfigKinds))
	for _, kind := range repository.ConfigKinds {
		list, err := client.List(ctx, kind)
		if err != nil && kind == "stream_routes" && streamDisabled(err) {
			// APISIX without stream_proxy has no stream routes.
			list, err = &APISIXListResponse{}, nil
		}
		if err != nil {
			return 0, nil, fmt.Errorf("listing %s: %w", kind, err)
		}
		byID := make(map[string]json.RawMessage, len(list.List))
		for _, node := range list.List {
			// the key after /apisix/<kind>/: secret managers' ids hold a slash
			id := strings.TrimPrefix(node.Key, "/apisix/"+kind+"/")
			if id == node.Key {
				id = node.Key[strings.LastIndex(node.Key, "/")+1:]
			}
			if id == "" {
				continue
			}
			value := node.Value
			if kind == "ssls" {
				// APISIX never returns private keys: keep the recorded ones.
				previous, found, err := store.Get(ctx, env, kind, id)
				if err != nil {
					return 0, nil, fmt.Errorf("reading ssl %s: %w", id, err)
				}
				if found {
					value = sealing.KeepSSLKeys(value, previous)
				}
			}
			if kind == "secrets" && client.sealer != nil {
				if value, err = client.sealer.SealSecretCredentials(id, value); err != nil {
					return 0, nil, fmt.Errorf("sealing secret manager %s: %w", id, err)
				}
			}
			byID[id] = value
		}
		all[kind] = byID
		counts[kind] = len(byID)
	}
	rev, err := store.ReplaceAll(ctx, env, all)
	return rev, counts, err
}

// streamDisabled tells the error APISIX answers for stream routes when its
// stream proxy is off.
func streamDisabled(err error) bool {
	var ge *GatewayError
	return errors.As(err, &ge) && ge.Status == 400 && strings.Contains(ge.Message, "stream mode is disabled")
}
