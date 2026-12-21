package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// ConfigReplacer replaces an environment's whole gateway configuration.
type ConfigReplacer interface {
	ReplaceAll(ctx context.Context, env uuid.UUID, all map[string]map[string]json.RawMessage) (int64, error)
}

// ImportGatewayConfig copies every gateway resource of the APISIX behind
// `client` into `store` for `env`, as one revision: the first migration of an
// environment, and a resync if a write-through ever failed. Kinds absent from
// APISIX are emptied. Returns the revision and the count per kind.
func ImportGatewayConfig(ctx context.Context, client *APISIXClient, store ConfigReplacer, env uuid.UUID) (int64, map[string]int, error) {
	all := make(map[string]map[string]json.RawMessage, len(repository.ConfigKinds))
	counts := make(map[string]int, len(repository.ConfigKinds))
	for _, kind := range repository.ConfigKinds {
		list, err := client.List(ctx, kind)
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
			byID[id] = node.Value
		}
		all[kind] = byID
		counts[kind] = len(byID)
	}
	rev, err := store.ReplaceAll(ctx, env, all)
	return rev, counts, err
}
