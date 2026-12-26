// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// BackupConfig represents the Git backup configuration.
type BackupConfig struct {
	Provider string `json:"provider"` // github, gitlab, bitbucket
	RepoURL  string `json:"repo_url"`
	Branch   string `json:"branch"`
	Token    string `json:"token"` // stored encrypted
}

// BackupCommit represents a single backup commit.
type BackupCommit struct {
	SHA     string    `json:"sha"`
	Message string    `json:"message"`
	Date    time.Time `json:"date"`
	Author  string    `json:"author"`
}

// backupVersion is the layout written: environments/<slug>/<kind>.json,
// each a map of resource id to value. Version 1 (apisix/<kind>.json, the
// Admin API's lists) was the default environment's alone.
const backupVersion = "2"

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
	Entries(ctx context.Context, env uuid.UUID, kind string) ([]repository.Entry, error)
	Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error)
}

// BackupClients gives an APISIX environment's Admin API client.
type BackupClients interface {
	GetClient(ctx context.Context, env uuid.UUID) (*APISIXClient, error)
}

// apisixKinds are the APISIX environments' resources, in the order a
// restore writes them (what is referred to first).
var apisixKinds = []string{
	"protos", "upstreams", "services", "consumers", "consumer_groups",
	"global_rules", "plugin_configs", "plugin_metadata",
	"routes", "stream_routes", "ssls",
}

// BackupPreview shows what a restore would change.
type BackupPreview struct {
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Deleted  []string `json:"deleted"`
}

// BackupService handles git-based backup and restore of every environment.
type BackupService struct {
	settingsRepo *repository.SettingsRepository
	crypto       *CryptoService
	logger       *zap.Logger
	workDir      string

	envs    BackupEnvironments
	store   BackupStore
	clients BackupClients
}

func NewBackupService(
	settingsRepo *repository.SettingsRepository,
	crypto *CryptoService,
	logger *zap.Logger,
) *BackupService {
	return &BackupService{
		settingsRepo: settingsRepo,
		crypto:       crypto,
		logger:       logger,
		workDir:      filepath.Join(os.TempDir(), "fuseone-backup"),
	}
}

// SetEnvironments sets where the environments and their resources are:
// fuseone-gw's store, or each APISIX environment's Admin API.
func (s *BackupService) SetEnvironments(envs BackupEnvironments, store BackupStore, clients BackupClients) {
	s.envs, s.store, s.clients = envs, store, clients
}

// collect writes every environment's resources, and the manifest, to dir.
func (s *BackupService) collect(ctx context.Context, dir string) error {
	envs, err := s.envs.List(ctx)
	if err != nil {
		return fmt.Errorf("listing environments: %w", err)
	}
	manifest := BackupManifest{Version: backupVersion, Timestamp: time.Now().UTC(), Instance: "fuseone-api-gateway"}
	for _, env := range envs {
		resources, err := s.resourcesOf(ctx, env)
		if err != nil {
			return fmt.Errorf("environment %s: %w", env.Slug, err)
		}
		envDir := filepath.Join(dir, "environments", env.Slug)
		if err := os.MkdirAll(envDir, 0o755); err != nil {
			return err
		}
		for kind, byID := range resources {
			data, err := json.MarshalIndent(byID, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(envDir, kind+".json"), data, 0o644); err != nil {
				return fmt.Errorf("write %s/%s: %w", env.Slug, kind, err)
			}
		}
		manifest.Environments = append(manifest.Environments, BackupEnvironment{Slug: env.Slug, Name: env.Name, Engine: env.Engine})
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	return os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644)
}

// resourcesOf reads an environment's resources, by kind and id (kinds with
// none left out).
func (s *BackupService) resourcesOf(ctx context.Context, env model.Environment) (map[string]map[string]json.RawMessage, error) {
	out := map[string]map[string]json.RawMessage{}
	if env.Engine == EngineFuseoneGW {
		for _, kind := range append(slices.Clone(repository.ConfigKinds), repository.GatewayOnlyKinds...) {
			entries, err := s.store.Entries(ctx, env.ID, kind)
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if out[kind] == nil {
					out[kind] = map[string]json.RawMessage{}
				}
				out[kind][e.ID] = e.Value
			}
		}
		return out, nil
	}
	client, err := s.clients.GetClient(ctx, env.ID)
	if err == nil && client == nil {
		err = fmt.Errorf("no Admin API client")
	}
	if err != nil {
		return nil, err
	}
	for _, kind := range apisixKinds {
		list, err := client.List(ctx, kind)
		if err != nil {
			s.logger.Warn("failed to list resource", zap.String("environment", env.Slug), zap.String("resource", kind), zap.Error(err))
			continue
		}
		for _, node := range list.List {
			if out[kind] == nil {
				out[kind] = map[string]json.RawMessage{}
			}
			out[kind][filepath.Base(node.Key)] = node.Value
		}
	}
	return out, nil
}

// apply restores the backup in dir: each environment it carries into the
// environment of the same slug here (a resource is written, none deleted).
// One from version 1 goes to the default environment.
func (s *BackupService) apply(ctx context.Context, dir string) (*RestoreResult, error) {
	result := &RestoreResult{Skipped: []string{}}
	envs, err := s.envs.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing environments: %w", err)
	}
	bySlug := map[string]model.Environment{}
	for _, env := range envs {
		bySlug[env.Slug] = env
	}

	if _, err := os.Stat(filepath.Join(dir, "environments")); os.IsNotExist(err) {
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
	}

	slugs, err := os.ReadDir(filepath.Join(dir, "environments"))
	if err != nil {
		return nil, err
	}
	for _, d := range slugs {
		if !d.IsDir() {
			continue
		}
		env, ok := bySlug[d.Name()]
		if !ok {
			result.Skipped = append(result.Skipped, d.Name()+": no such environment here")
			continue
		}
		resources, err := readVersion2(filepath.Join(dir, "environments", d.Name()))
		if err != nil {
			return nil, fmt.Errorf("environment %s: %w", d.Name(), err)
		}
		s.restoreInto(ctx, env, resources, result)
	}
	return result, nil
}

// readVersion2 reads an environment's <kind>.json files (id to value).
func readVersion2(dir string) (map[string]map[string]json.RawMessage, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]json.RawMessage{}
	for _, f := range files {
		kind, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok || f.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			return nil, err
		}
		var byID map[string]json.RawMessage
		if err := json.Unmarshal(data, &byID); err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name(), err)
		}
		out[kind] = byID
	}
	return out, nil
}

// readVersion1 reads apisix/<kind>.json files (the Admin API's lists).
func readVersion1(dir string) (map[string]map[string]json.RawMessage, error) {
	out := map[string]map[string]json.RawMessage{}
	for _, kind := range apisixKinds {
		data, err := os.ReadFile(filepath.Join(dir, kind+".json"))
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
			if out[kind] == nil {
				out[kind] = map[string]json.RawMessage{}
			}
			out[kind][filepath.Base(node.Key)] = node.Value
		}
	}
	return out, nil
}

// restoreInto writes resources to env: on fuseone-gw as one revision (all
// or none), on APISIX one by one, in apisixKinds' order.
func (s *BackupService) restoreInto(ctx context.Context, env model.Environment, resources map[string]map[string]json.RawMessage, result *RestoreResult) {
	if env.Engine == EngineFuseoneGW {
		var writes []repository.Write
		for _, kind := range append(slices.Clone(repository.ConfigKinds), repository.GatewayOnlyKinds...) {
			for _, id := range slices.Sorted(maps.Keys(resources[kind])) {
				writes = append(writes, repository.Write{Kind: kind, ID: id, Value: resources[kind][id]})
			}
		}
		for kind := range resources {
			if !slices.Contains(repository.ConfigKinds, kind) && !slices.Contains(repository.GatewayOnlyKinds, kind) {
				result.Skipped = append(result.Skipped, env.Slug+"/"+kind+": not a FuseOne Gateway resource")
			}
		}
		if _, err := s.store.Batch(ctx, env.ID, func(repository.BatchReader) ([]repository.Write, error) { return writes, nil }); err != nil {
			result.Skipped = append(result.Skipped, env.Slug+": "+err.Error())
			return
		}
		result.Applied += len(writes)
		return
	}
	client, err := s.clients.GetClient(ctx, env.ID)
	if err == nil && client == nil {
		err = fmt.Errorf("no Admin API client")
	}
	if err != nil {
		result.Skipped = append(result.Skipped, env.Slug+": "+err.Error())
		return
	}
	for kind := range resources {
		if !slices.Contains(apisixKinds, kind) {
			result.Skipped = append(result.Skipped, env.Slug+"/"+kind+": not an API Gateway resource on this engine")
		}
	}
	for _, kind := range apisixKinds {
		for _, id := range slices.Sorted(maps.Keys(resources[kind])) {
			if _, err := client.Update(ctx, kind, id, resources[kind][id]); err != nil {
				s.logger.Warn("failed to restore resource", zap.String("environment", env.Slug),
					zap.String("resource", kind), zap.String("id", id), zap.Error(err))
				result.Skipped = append(result.Skipped, env.Slug+"/"+kind+"/"+id+": "+err.Error())
				continue
			}
			result.Applied++
		}
	}
}

func (s *BackupService) auth(token string) *http.BasicAuth {
	return &http.BasicAuth{
		Username: "fuseone", // token-based auth uses any username
		Password: token,
	}
}

// TestConnection tests the Git repo connectivity.
func (s *BackupService) TestConnection(ctx context.Context, cfg BackupConfig) error {
	dir, err := os.MkdirTemp("", "fuseone-backup-test-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	_, err = git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{
		URL:           cfg.RepoURL,
		Auth:          s.auth(cfg.Token),
		Depth:         1,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(cfg.Branch),
	})
	if err != nil {
		return fmt.Errorf("clone failed: %w", err)
	}

	return nil
}

// CreateBackup collects all resources and commits them to the Git repo.
func (s *BackupService) CreateBackup(ctx context.Context, cfg BackupConfig) (*BackupCommit, error) {
	// Clone the repo
	dir, err := os.MkdirTemp("", "fuseone-backup-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{
		URL:           cfg.RepoURL,
		Auth:          s.auth(cfg.Token),
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(cfg.Branch),
	})
	if err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}

	// every environment's resources, and the manifest
	if err := s.collect(ctx, dir); err != nil {
		return nil, err
	}

	// Collect database settings
	dbDir := filepath.Join(dir, "database")
	os.MkdirAll(dbDir, 0755)

	dbTables := []string{
		"system_settings", "environments",
	}
	for _, table := range dbTables {
		value, err := s.settingsRepo.Get(ctx, table)
		if err != nil || value == nil {
			continue
		}
		filename := filepath.Join(dbDir, table+".json")
		os.WriteFile(filename, value, 0644)
	}

	// Stage all files
	if _, err := wt.Add("."); err != nil {
		return nil, fmt.Errorf("git add: %w", err)
	}

	// Check if there are changes
	status, err := wt.Status()
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	if status.IsClean() {
		return nil, fmt.Errorf("no changes to backup")
	}

	// Commit
	commitMsg := fmt.Sprintf("backup: %s", time.Now().UTC().Format("2006-01-02 15:04:05 UTC"))
	hash, err := wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "FuseOne API Gateway",
			Email: "backup@fuseone.io",
			When:  time.Now(),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	// Push
	if err := repo.PushContext(ctx, &git.PushOptions{
		Auth: s.auth(cfg.Token),
	}); err != nil {
		return nil, fmt.Errorf("push: %w", err)
	}

	commit, _ := repo.CommitObject(hash)
	return &BackupCommit{
		SHA:     hash.String()[:8],
		Message: commitMsg,
		Date:    commit.Author.When,
		Author:  commit.Author.Name,
	}, nil
}

// GetHistory returns the list of backup commits.
func (s *BackupService) GetHistory(ctx context.Context, cfg BackupConfig) ([]BackupCommit, error) {
	dir, err := os.MkdirTemp("", "fuseone-backup-hist-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{
		URL:           cfg.RepoURL,
		Auth:          s.auth(cfg.Token),
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(cfg.Branch),
	})
	if err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}

	ref, err := repo.Head()
	if err != nil {
		return nil, fmt.Errorf("head: %w", err)
	}

	iter, err := repo.Log(&git.LogOptions{
		From:  ref.Hash(),
		Order: git.LogOrderCommitterTime,
	})
	if err != nil {
		return nil, fmt.Errorf("log: %w", err)
	}

	var commits []BackupCommit
	count := 0
	iter.ForEach(func(c *object.Commit) error {
		if count >= 50 {
			return fmt.Errorf("limit")
		}
		commits = append(commits, BackupCommit{
			SHA:     c.Hash.String()[:8],
			Message: c.Message,
			Date:    c.Author.When,
			Author:  c.Author.Name,
		})
		count++
		return nil
	})

	if commits == nil {
		commits = []BackupCommit{}
	}
	return commits, nil
}

// PreviewRestore shows what a restore from a specific commit would change.
func (s *BackupService) PreviewRestore(ctx context.Context, cfg BackupConfig, sha string) (*BackupPreview, error) {
	dir, err := os.MkdirTemp("", "fuseone-backup-preview-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{
		URL:           cfg.RepoURL,
		Auth:          s.auth(cfg.Token),
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(cfg.Branch),
	})
	if err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}

	// Find the commit
	commitIter, err := repo.CommitObjects()
	if err != nil {
		return nil, fmt.Errorf("commit objects: %w", err)
	}

	var targetCommit *object.Commit
	commitIter.ForEach(func(c *object.Commit) error {
		if c.Hash.String()[:len(sha)] == sha {
			targetCommit = c
			return fmt.Errorf("found")
		}
		return nil
	})

	if targetCommit == nil {
		return nil, fmt.Errorf("commit %s not found", sha)
	}

	// List files in that commit
	tree, err := targetCommit.Tree()
	if err != nil {
		return nil, fmt.Errorf("tree: %w", err)
	}

	var files []string
	tree.Files().ForEach(func(f *object.File) error {
		files = append(files, f.Name)
		return nil
	})

	return &BackupPreview{
		Added:    files,
		Modified: []string{},
		Deleted:  []string{},
	}, nil
}

// Restore applies the backup from a specific commit.
func (s *BackupService) Restore(ctx context.Context, cfg BackupConfig, sha string) (*RestoreResult, error) {
	dir, err := os.MkdirTemp("", "fuseone-backup-restore-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{
		URL:           cfg.RepoURL,
		Auth:          s.auth(cfg.Token),
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(cfg.Branch),
	})
	if err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}

	// Find and checkout the commit
	commitIter, err := repo.CommitObjects()
	if err != nil {
		return nil, fmt.Errorf("commit objects: %w", err)
	}

	var targetHash plumbing.Hash
	found := false
	commitIter.ForEach(func(c *object.Commit) error {
		if c.Hash.String()[:len(sha)] == sha {
			targetHash = c.Hash
			found = true
			return fmt.Errorf("found")
		}
		return nil
	})

	if !found {
		return nil, fmt.Errorf("commit %s not found", sha)
	}

	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}

	if err := wt.Checkout(&git.CheckoutOptions{Hash: targetHash}); err != nil {
		return nil, fmt.Errorf("checkout: %w", err)
	}

	return s.apply(ctx, dir)
}
