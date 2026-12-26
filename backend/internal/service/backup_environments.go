// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// backupVersion is the layout written: environments/<slug>/<kind>.json,
// each a map of resource id to value, and the environments in the
// manifest. Version 1.0 (apisix/<kind>.json, the Admin API's lists) was the
// default environment's alone.
const backupVersion = "2"

// legacyBackupVersion is version 1's manifest.
const legacyBackupVersion = "1.0"

// BackupManifest is written as manifest.json in the backup repo.
type BackupManifest struct {
	Version      string              `json:"version"`
	Timestamp    time.Time           `json:"timestamp"`
	Instance     string              `json:"instance"`
	Environments []BackupEnvironment `json:"environments,omitempty"`
}

// BackupEnvironment is an environment a backup carries.
type BackupEnvironment struct {
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	Engine string `json:"engine"`
}

// RestoreResult tells what a restore did.
type RestoreResult struct {
	// Applied counts the resources written.
	Applied int `json:"applied"`
	// Skipped says what was left out, and why.
	Skipped []string `json:"skipped"`
}

// BackupEnvironments lists the environments backed up and restored.
type BackupEnvironments interface {
	List(ctx context.Context) ([]model.Environment, error)
	GetDefault(ctx context.Context) (*model.Environment, error)
}

// BackupStore is fuseone-gw's configuration store.
type BackupStore interface {
	ReadAll(ctx context.Context, env uuid.UUID, kinds []string) (map[string][]repository.Entry, int64, error)
	Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error)
}

// BackupClients gives an environment's Admin API client (for a FuseOne
// Gateway one, the client over its store: its sealer opens what is sealed).
type BackupClients interface {
	GetClient(ctx context.Context, env uuid.UUID) (*APISIXClient, error)
}

// adminKinds are the APISIX environments' resources, in the order a restore
// writes them: what is referred to first (secret managers by $secret://,
// groups by their consumers, upstreams by services and routes).
var adminKinds = []string{
	"secrets", "protos", "upstreams", "services", "consumer_groups", "consumers",
	"global_rules", "plugin_configs", "plugin_metadata",
	"routes", "stream_routes", "ssls",
}

// gatewayKinds are a FuseOne Gateway environment's resources.
func gatewayKinds() []string {
	return append(slices.Clone(repository.ConfigKinds), repository.GatewayOnlyKinds...)
}

// envDir is the directory of an environment's slug in a backup: one path
// component whatever the slug holds ("team/qa" is "team%2Fqa").
func envDir(slug string) (string, error) {
	d := url.PathEscape(slug)
	if d == "" || d == "." || d == ".." {
		return "", fmt.Errorf("environment slug %q cannot be a directory", slug)
	}
	return d, nil
}

// collect writes every environment's resources, and the manifest, to dir
// (a clone of the backup repository): what it manages is written anew, so a
// resource or an environment gone since the last backup is gone from it. A
// resource that cannot be read fails it: a backup is all or nothing.
func (s *BackupService) collect(ctx context.Context, dir string) error {
	envs, err := s.envs.List(ctx)
	if err != nil {
		return fmt.Errorf("listing environments: %w", err)
	}
	// what earlier backups wrote (version 1 included); removed, not
	// followed, if the repository made any a link
	for _, managed := range []string{"environments", "apisix", "database", "manifest.json"} {
		if err := os.RemoveAll(filepath.Join(dir, managed)); err != nil {
			return err
		}
	}
	manifest := BackupManifest{Version: backupVersion, Timestamp: time.Now().UTC(), Instance: "fuseone-api-gateway",
		Environments: []BackupEnvironment{}}
	for _, env := range envs {
		sub, err := envDir(env.Slug)
		if err != nil {
			return err
		}
		resources, err := s.resourcesOf(ctx, env)
		if err != nil {
			return fmt.Errorf("environment %s: %w", env.Slug, err)
		}
		path := filepath.Join(dir, "environments", sub)
		if err := os.MkdirAll(path, 0o755); err != nil {
			return err
		}
		for kind, byID := range resources {
			data, err := json.MarshalIndent(byID, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(path, kind+".json"), data, 0o644); err != nil {
				return fmt.Errorf("write %s/%s: %w", env.Slug, kind, err)
			}
		}
		manifest.Environments = append(manifest.Environments, BackupEnvironment{Slug: env.Slug, Name: env.Name, Engine: env.Engine})
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	return os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644)
}

// resourcesOf reads an environment's resources, by kind and id (kinds with
// none left out): a FuseOne Gateway one as one revision of its store, an
// APISIX one from its Admin API, secret managers' credentials sealed.
func (s *BackupService) resourcesOf(ctx context.Context, env model.Environment) (map[string]map[string]json.RawMessage, error) {
	out := map[string]map[string]json.RawMessage{}
	var client *APISIXClient
	add := func(kind, id string, value json.RawMessage) error {
		// Old store rows and installations without a key can hold plaintext.
		// Protect them exactly as we protect an Admin API response.
		if kind == "secrets" && sealing.HasPlainSecretCredentials(id, value) {
			var err error
			if client == nil {
				client, err = s.clientOf(ctx, env.ID)
				if err != nil {
					return err
				}
			}
			sealer := clientSealer(client)
			if sealer == nil {
				return fmt.Errorf("secret manager %s: set GATEWAY_CONFIG_KEY to back up its credentials", id)
			}
			value, err = sealer.SealSecretCredentials(id, value)
			if err != nil {
				return fmt.Errorf("sealing secret manager %s: %w", id, err)
			}
		}
		if out[kind] == nil {
			out[kind] = map[string]json.RawMessage{}
		}
		out[kind][id] = value
		return nil
	}
	if env.Engine == EngineFuseoneGW {
		all, _, err := s.store.ReadAll(ctx, env.ID, gatewayKinds())
		if err != nil {
			return nil, err
		}
		for kind, entries := range all {
			for _, e := range entries {
				if err := add(kind, e.ID, e.Value); err != nil {
					return nil, err
				}
			}
		}
		return out, nil
	}
	client, err := s.clientOf(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	for _, kind := range adminKinds {
		list, err := client.List(ctx, kind)
		if err != nil && kind == "stream_routes" && streamDisabled(err) {
			continue // APISIX without stream_proxy has no stream routes
		}
		if err != nil {
			return nil, fmt.Errorf("listing %s: %s", kind, adminBackupError(err))
		}
		for _, node := range list.List {
			// the key after /apisix/<kind>/: secret managers' ids hold a slash
			id := strings.TrimPrefix(node.Key, "/apisix/"+kind+"/")
			if id == node.Key {
				id = node.Key[strings.LastIndex(node.Key, "/")+1:]
			}
			if id == "" {
				continue
			}
			if err := add(kind, id, node.Value); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// clientOf is env's Admin API client.
func (s *BackupService) clientOf(ctx context.Context, env uuid.UUID) (*APISIXClient, error) {
	client, err := s.clients.GetClient(ctx, env)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	return client, err
}

// clientSealer is the sealer a client seals and opens with (nil: none).
func clientSealer(c *APISIXClient) *sealing.Sealer {
	if c == nil {
		return nil
	}
	if c.store != nil {
		return c.store.sealer
	}
	return c.sealer
}

// readManifest reads dir's manifest (nil when there is none).
func readManifest(dir string) (*BackupManifest, error) {
	data, err := readRegular(filepath.Join(dir, "manifest.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m BackupManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	return &m, nil
}

// readRegular reads a regular file: a link (a repository can hold one) is
// refused, not followed.
func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	return os.ReadFile(path)
}

// apply restores the backup in dir, by its manifest's version: each
// environment of a version 2 into the environment of the same slug here,
// a version 1 into the default environment. A resource is written, none
// deleted.
func (s *BackupService) apply(ctx context.Context, dir string) (*RestoreResult, error) {
	result := &RestoreResult{Skipped: []string{}}
	manifest, err := readManifest(dir)
	if err != nil {
		return nil, err
	}
	version := ""
	if manifest != nil {
		version = manifest.Version
	} else if _, err := os.Lstat(filepath.Join(dir, "apisix")); err == nil {
		version = legacyBackupVersion // the earliest backups had no manifest
	}
	switch version {
	case backupVersion:
		if err := checkLayoutDir(filepath.Join(dir, "environments")); err != nil {
			return nil, err
		}
	case legacyBackupVersion:
		if err := checkLayoutDir(filepath.Join(dir, "apisix")); err != nil {
			return nil, err
		}
		def, err := s.envs.GetDefault(ctx)
		if err != nil || def == nil {
			return nil, fmt.Errorf("a version 1 backup goes to the default environment: none found")
		}
		resources, err := readVersion1(filepath.Join(dir, "apisix"))
		if err != nil {
			return nil, err
		}
		s.restoreInto(ctx, *def, resources, result)
		return result, nil
	default:
		return nil, fmt.Errorf("backup version %q is not known", version)
	}

	envs, err := s.envs.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing environments: %w", err)
	}
	bySlug := map[string]model.Environment{}
	for _, env := range envs {
		bySlug[env.Slug] = env
	}
	for _, carried := range manifest.Environments {
		env, ok := bySlug[carried.Slug]
		if !ok {
			result.Skipped = append(result.Skipped, carried.Slug+": no such environment here")
			continue
		}
		sub, err := envDir(carried.Slug)
		if err != nil {
			result.Skipped = append(result.Skipped, err.Error())
			continue
		}
		resources, err := readVersion2(filepath.Join(dir, "environments", sub))
		if err != nil {
			return nil, fmt.Errorf("environment %s: %w", carried.Slug, err)
		}
		s.restoreInto(ctx, env, resources, result)
	}
	return result, nil
}

// A layout directory can be absent for an empty backup. Lstat on the
// file itself would follow a link in a parent directory.
func checkLayoutDir(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", filepath.Base(dir))
	}
	return nil
}

// readVersion2 reads an environment's <kind>.json files (id to value): the
// known kinds' only. An environment with none has no directory.
func readVersion2(dir string) (map[string]map[string]json.RawMessage, error) {
	out := map[string]map[string]json.RawMessage{}
	if info, err := os.Lstat(dir); os.IsNotExist(err) {
		return out, nil
	} else if err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", filepath.Base(dir))
	}
	for _, kind := range append(gatewayKinds(), adminKinds...) {
		if _, done := out[kind]; done {
			continue
		}
		data, err := readRegular(filepath.Join(dir, kind+".json"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var byID map[string]json.RawMessage
		if err := json.Unmarshal(data, &byID); err != nil {
			return nil, fmt.Errorf("%s.json: %w", kind, err)
		}
		out[kind] = byID
	}
	return out, nil
}

// readVersion1 reads apisix/<kind>.json files (the Admin API's lists).
func readVersion1(dir string) (map[string]map[string]json.RawMessage, error) {
	out := map[string]map[string]json.RawMessage{}
	for _, kind := range adminKinds {
		data, err := readRegular(filepath.Join(dir, kind+".json"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var list APISIXListResponse
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("%s.json: %w", kind, err)
		}
		for _, node := range list.List {
			id := strings.TrimPrefix(node.Key, "/apisix/"+kind+"/")
			if id == node.Key {
				id = node.Key[strings.LastIndex(node.Key, "/")+1:]
			}
			if id == "" {
				continue
			}
			if out[kind] == nil {
				out[kind] = map[string]json.RawMessage{}
			}
			out[kind][id] = node.Value
		}
	}
	return out, nil
}

// restoreInto writes resources to env: on fuseone-gw as one revision (all
// or none), on APISIX one by one, in adminKinds' order.
func (s *BackupService) restoreInto(ctx context.Context, env model.Environment, resources map[string]map[string]json.RawMessage, result *RestoreResult) {
	if env.Engine == EngineFuseoneGW {
		s.restoreGateway(ctx, env, resources, result)
		return
	}
	client, err := s.clientOf(ctx, env.ID)
	if err != nil {
		result.Skipped = append(result.Skipped, env.Slug+": "+err.Error())
		return
	}
	for kind := range resources {
		if !slices.Contains(adminKinds, kind) {
			result.Skipped = append(result.Skipped, env.Slug+"/"+kind+": not an API Gateway resource on this engine")
		}
	}
	// All key errors are detectable before the first PUT. The Admin API
	// cannot roll back writes already made.
	sealer := clientSealer(client)
	type update struct {
		kind, id string
		value    json.RawMessage
	}
	var updates []update
	for _, kind := range adminKinds {
		for _, id := range slices.Sorted(maps.Keys(resources[kind])) {
			value, err := openSealed(sealer, resources[kind][id])
			if err != nil {
				result.Skipped = append(result.Skipped, env.Slug+": "+kind+"/"+id+" "+err.Error()+": the environment is left as it was")
				return
			}
			updates = append(updates, update{kind, id, value})
		}
	}
	for _, u := range updates {
		if _, err := client.Update(ctx, u.kind, u.id, u.value); err != nil {
			reason := adminBackupError(err)
			s.logger.Warn("failed to restore resource", zap.String("environment", env.Slug),
				zap.String("resource", u.kind), zap.String("id", u.id), zap.String("reason", reason))
			result.Skipped = append(result.Skipped, env.Slug+"/"+u.kind+"/"+u.id+": "+reason)
			continue
		}
		result.Applied++
	}
}

// The Admin API may repeat plaintext from the request in its error body.
func adminBackupError(err error) string {
	var ge *GatewayError
	if errors.As(err, &ge) {
		return fmt.Sprintf("Admin API returned HTTP %d", ge.Status)
	}
	var refused *adminError
	if errors.As(err, &refused) {
		return fmt.Sprintf("Admin API returned HTTP %d", refused.status)
	}
	if errors.Is(err, context.Canceled) {
		return "Admin API request cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Admin API request timed out"
	}
	return "Admin API request failed"
}

// errUnreadable is a sealed value the destination cannot open.
var errUnreadable = errors.New("sealed with another GATEWAY_CONFIG_KEY, or none is set")

// Restored lists are available to rules in the same batch. Flow target
// checks must still see the destination's existing flows.
type restoreRuleReader struct {
	repository.Reader
	lists map[string]json.RawMessage
}

func (r restoreRuleReader) Get(kind, id string) (json.RawMessage, bool, error) {
	if kind == "lists" {
		if v, ok := r.lists[id]; ok {
			return v, true, nil
		}
	}
	return r.Reader.Get(kind, id)
}

// restoreGateway writes resources to a FuseOne Gateway environment, as one
// revision: global rules as the platform flows they become, certificates
// keeping their stored keys when the backup has none (an Admin API
// backup), secret managers' credentials sealed. A sealed value this
// instance cannot open, or a global rule's flow colliding, leaves the
// environment as it was.
func (s *BackupService) restoreGateway(ctx context.Context, env model.Environment, resources map[string]map[string]json.RawMessage, result *RestoreResult) {
	for kind := range resources {
		if !slices.Contains(gatewayKinds(), kind) {
			result.Skipped = append(result.Skipped, env.Slug+"/"+kind+": not a FuseOne Gateway resource")
		}
	}
	var sealer *sealing.Sealer
	if client, err := s.clientOf(ctx, env.ID); err == nil {
		sealer = clientSealer(client)
	}
	// everything sealed must open here, else it would be stored unreadable
	for _, kind := range gatewayKinds() {
		for _, id := range slices.Sorted(maps.Keys(resources[kind])) {
			if _, err := openSealed(sealer, resources[kind][id]); err != nil {
				result.Skipped = append(result.Skipped, env.Slug+": "+kind+"/"+id+" "+err.Error()+": the environment is left as it was")
				return
			}
		}
	}
	var keptOut []string
	written := 0
	_, err := s.store.Batch(ctx, env.ID, func(r repository.BatchReader) ([]repository.Write, error) {
		keptOut, written = nil, 0
		var writes []repository.Write
		for _, kind := range gatewayKinds() {
			if kind == "global_rules" {
				continue // as platform flows, below
			}
			for _, id := range slices.Sorted(maps.Keys(resources[kind])) {
				value := resources[kind][id]
				switch kind {
				case "ssls":
					previous, found, err := r.Get(kind, id)
					if err != nil {
						return nil, err
					}
					if found {
						value = sealing.KeepSSLKeys(value, previous)
					}
					if !hasSSLKey(value) {
						keptOut = append(keptOut, env.Slug+"/ssls/"+id+": the backup has no private key for it, the stored certificate is kept")
						continue
					}
				case "secrets":
					if sealing.HasPlainSecretCredentials(id, value) {
						if sealer == nil {
							keptOut = append(keptOut, env.Slug+"/secrets/"+id+": its credentials are kept sealed, set GATEWAY_CONFIG_KEY")
							continue
						}
						sealed, err := sealer.SealSecretCredentials(id, value)
						if err != nil {
							return nil, err
						}
						value = sealed
					}
				}
				writes = append(writes, repository.Write{Kind: kind, ID: id, Value: value})
			}
		}
		rules := make([]repository.Entry, 0, len(resources["global_rules"]))
		for _, id := range slices.Sorted(maps.Keys(resources["global_rules"])) {
			if target := GlobalRuleFlowID(id); resources["platform_flows"][target] != nil {
				return nil, fmt.Errorf("global rule %s and platform flow %s share a target", id, target)
			}
			rules = append(rules, repository.Entry{ID: id, Value: resources["global_rules"][id]})
		}
		// Convert the matching legacy representation in place. Unrelated
		// rules and flows are left alone.
		flows, err := planRuleFlows(restoreRuleReader{r, resources["lists"]}, rules, true)
		if err != nil {
			return nil, err
		}
		written = len(writes) + len(rules)
		writes = append(writes, flows...)
		return writes, nil
	})
	if err != nil {
		result.Skipped = append(result.Skipped, env.Slug+": "+err.Error()+": the environment is left as it was")
		return
	}
	result.Skipped = append(result.Skipped, keptOut...)
	result.Applied += written
}

// hasSSLKey tells a certificate value that carries its private key.
func hasSSLKey(value json.RawMessage) bool {
	var v struct {
		Key  string   `json:"key"`
		Keys []string `json:"keys"`
	}
	return json.Unmarshal(value, &v) == nil && (v.Key != "" || len(v.Keys) > 0)
}

// openSealed is value with each sealed string opened by sealer:
// errUnreadable when one cannot be.
func openSealed(sealer *sealing.Sealer, value json.RawMessage) (json.RawMessage, error) {
	if !strings.Contains(string(value), sealing.Prefix) {
		return value, nil
	}
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return nil, err
	}
	var walk func(any) (any, error)
	walk = func(x any) (any, error) {
		switch t := x.(type) {
		case string:
			if !sealing.IsSealed(t) {
				return t, nil
			}
			if sealer == nil {
				return nil, errUnreadable
			}
			plain, err := sealer.Open(t)
			if err != nil {
				return nil, errUnreadable
			}
			return plain, nil
		case map[string]any:
			for k, val := range t {
				opened, err := walk(val)
				if err != nil {
					return nil, err
				}
				t[k] = opened
			}
		case []any:
			for i, val := range t {
				opened, err := walk(val)
				if err != nil {
					return nil, err
				}
				t[i] = opened
			}
		}
		return x, nil
	}
	opened, err := walk(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(opened)
}
