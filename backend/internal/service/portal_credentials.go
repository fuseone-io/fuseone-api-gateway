// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// A portal subscription has a consumer of its own, dev-<subscription id>,
// in each environment its API is published to: the key its developer
// issued, the plan's group, and the API's service there as the service it
// is bound to (fuseone-gw serves it on that service's routes alone). The
// consumers are reconciled from the subscription and its credential: on a
// transition, a key issued, a deployment, and every minute what is left.

var (
	ErrSubscriptionNotFound  = errors.New("subscription not found")
	ErrSubscriptionNotActive = errors.New("the subscription is not active")
	ErrAlreadySubscribed     = errors.New("there is already a subscription to this API")
	ErrPlanNotOffered        = errors.New("the API does not offer this plan")
	ErrPlanMissing           = errors.New("the plan does not exist in an environment the API is published to")
	errNoPortalKeys          = errors.New("portal keys are not configured")
)

// IssuedKey is a key just issued: shown once, never read back. Pending
// counts the environments its consumer is still to reach (the worker
// retries them). Unconfirmed counts the others its consumer was written
// to, where no gateway was seen applying it in time.
type IssuedKey struct {
	Key         string    `json:"key"`
	IssuedAt    time.Time `json:"issued_at"`
	Pending     int       `json:"pending_environments"`
	Unconfirmed int       `json:"unconfirmed_environments"`
}

// CapabilityObserver reads what the gateways of an environment confirmed.
type CapabilityObserver interface {
	Capabilities(ctx context.Context, env uuid.UUID) (*repository.CapabilityView, error)
}

// WithCapabilities has an issued key wait up to wait, reading o every
// every, for the gateways of the environments that took it to confirm it.
func (s *SubscriptionService) WithCapabilities(o CapabilityObserver, wait, every time.Duration) *SubscriptionService {
	s.observer, s.confirmWait, s.confirmEvery = o, wait, every
	return s
}

// WithPortalKeys seals the portal subscriptions' keys with c.
func (s *SubscriptionService) WithPortalKeys(c *CryptoService) *SubscriptionService {
	s.crypto = c
	return s
}

// SubscribeFromPortal asks, for the developer, for a subscription to api
// with one of the plans it offers. Pending until approved.
func (s *SubscriptionService) SubscribeFromPortal(ctx context.Context, api uuid.UUID, plan, notes string, developer uuid.UUID) (*model.Subscription, error) {
	offered, err := s.subRepo.OfferedPlans(ctx, api)
	if err != nil {
		return nil, err
	}
	if plan == "" || !slices.Contains(offered, plan) {
		return nil, ErrPlanNotOffered
	}
	mine, err := s.subRepo.List(ctx, "", &api, "")
	if err != nil {
		return nil, err
	}
	for _, other := range mine {
		if other.Origin == model.SubscriptionFromPortal && other.RequestedBy != nil && *other.RequestedBy == developer &&
			other.Status != model.SubscriptionRevoked {
			return nil, ErrAlreadySubscribed
		}
	}
	id := uuid.New()
	sub := &model.Subscription{
		ID:               id,
		ConsumerUsername: "dev-" + id.String(),
		ApiDefinitionID:  api,
		PlanID:           plan,
		Origin:           model.SubscriptionFromPortal,
		Status:           model.SubscriptionPending,
		RequestedBy:      &developer,
		Notes:            notes,
	}
	if err := s.subRepo.Create(ctx, sub); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return nil, ErrAlreadySubscribed
		}
		return nil, fmt.Errorf("creating subscription: %w", err)
	}
	return sub, nil
}

// IssueKey issues a new key for the developer's active portal
// subscription: its consumers get it everywhere the API is published, and
// the one before is accepted nowhere. The key is in the answer alone.
func (s *SubscriptionService) IssueKey(ctx context.Context, id, developer uuid.UUID) (*IssuedKey, error) {
	if s.crypto == nil {
		return nil, errNoPortalKeys
	}
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil || sub.Origin != model.SubscriptionFromPortal || sub.RequestedBy == nil || *sub.RequestedBy != developer {
		return nil, ErrSubscriptionNotFound
	}
	if sub.Status != model.SubscriptionActive {
		return nil, ErrSubscriptionNotActive
	}
	key, err := newPortalKey()
	if err != nil {
		return nil, err
	}
	sealed, err := s.crypto.Encrypt([]byte(key))
	if err != nil {
		return nil, errors.New("sealing the key failed")
	}
	sealedKey := base64.StdEncoding.EncodeToString(sealed)
	issued, err := s.subRepo.SetPortalKey(ctx, id, developer, sealedKey)
	if errors.Is(err, repository.ErrPortalKeyRefused) {
		return nil, ErrSubscriptionNotActive // changed meanwhile
	}
	if err != nil {
		return nil, err
	}
	failed, configured := s.reconcileCredential(ctx, id)
	return &IssuedKey{Key: key, IssuedAt: issued, Pending: len(failed),
		Unconfirmed: s.unconfirmed(ctx, id, sealedKey, configured)}, nil
}

// unconfirmed counts the environments of envs whose gateways the
// capability view has not shown serving the current revision, waiting up
// to confirmWait. A view that cannot be read confirms nothing; it never
// fails the answer, which holds the key.
func (s *SubscriptionService) unconfirmed(ctx context.Context, id uuid.UUID, sealedKey string, envs []uuid.UUID) int {
	if s.observer == nil || len(envs) == 0 || s.confirmWait <= 0 {
		return len(envs)
	}
	ctx, cancel := context.WithTimeout(ctx, s.confirmWait)
	defer cancel()
	tick := time.NewTicker(max(s.confirmEvery, time.Millisecond))
	defer tick.Stop()
	deadline, _ := ctx.Deadline()
	expired := func() bool { return ctx.Err() != nil || !time.Now().Before(deadline) }
	left := slices.Clone(envs)
	for {
		next := left[:0]
		for i, env := range left {
			// Include this read and the environments not yet visited,
			// keeping confirmations already obtained in this pass.
			outstanding := len(next) + len(left) - i
			if expired() {
				return outstanding
			}
			view, err := s.observer.Capabilities(ctx, env)
			if expired() {
				return outstanding
			}
			if err != nil || view == nil || view.State != repository.StateOK {
				next = append(next, env)
				continue
			}
			// OK is for the current configuration. A concurrent rotation
			// can have replaced our key since reconciliation. Check after
			// observing OK, without holding the credential lock while waiting.
			cred, err := s.subRepo.PortalCredential(ctx, id)
			if err != nil || expired() {
				return outstanding
			}
			if cred == nil || cred.KeySealed != sealedKey {
				return len(envs)
			}
		}
		left = next
		if len(left) == 0 {
			return 0
		}
		select {
		case <-ctx.Done():
			return len(left)
		case <-tick.C:
		}
	}
}

// newPortalKey is 256 random bits, prefixed to be told apart.
func newPortalKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "fo_" + base64.RawURLEncoding.EncodeToString(b), nil
}

// openKey is the key sealed holds.
func (s *SubscriptionService) openKey(sealed string) (string, error) {
	if s.crypto == nil {
		return "", errNoPortalKeys
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", errors.New("the sealed key is not readable")
	}
	key, err := s.crypto.Decrypt(raw)
	if err != nil {
		return "", errors.New("the sealed key cannot be opened")
	}
	return string(key), nil
}

// SetOfferedPlans sets the plans api offers on the portal, in order. Each
// must exist where the API is published (in the default environment while
// it is published nowhere).
func (s *SubscriptionService) SetOfferedPlans(ctx context.Context, api uuid.UUID, plans []string) error {
	clean, err := s.ValidateOfferedPlans(ctx, api, plans)
	if err != nil {
		return err
	}
	return s.subRepo.SetOfferedPlans(ctx, api, clean)
}

// ValidateOfferedPlans normalizes plan IDs and checks their availability
// before starting the transaction that saves the portal settings.
func (s *SubscriptionService) ValidateOfferedPlans(ctx context.Context, api uuid.UUID, plans []string) ([]string, error) {
	var clean []string
	for _, p := range plans {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	return clean, s.checkPlans(ctx, api, clean)
}

// OfferedPlans are the plans api offers on the portal.
func (s *SubscriptionService) OfferedPlans(ctx context.Context, api uuid.UUID) ([]string, error) {
	return s.subRepo.OfferedPlans(ctx, api)
}

// PortalPlans describe the plans api offers, as the environment it is
// shown from has them (the default one if the API is published there or
// nowhere, else one it is published to). A plan missing there is left out.
func (s *SubscriptionService) PortalPlans(ctx context.Context, api uuid.UUID) ([]model.PortalPlan, error) {
	ids, err := s.subRepo.OfferedPlans(ctx, api)
	if err != nil || len(ids) == 0 {
		return []model.PortalPlan{}, err
	}
	envs, err := s.planEnvironments(ctx, api)
	if err != nil {
		return nil, err
	}
	env := envs[0]
	if def, err := s.envs.GetDefault(ctx); err == nil && def != nil && slices.Contains(envs, def.ID) {
		env = def.ID
	}
	client, err := s.clients.GetClient(ctx, env)
	if err != nil || client == nil {
		return nil, fmt.Errorf("no gateway client for the plans' environment: %v", err)
	}
	plans := []model.PortalPlan{}
	for _, id := range ids {
		group, found, err := readValue(ctx, client, "consumer_groups", id)
		if err != nil {
			return nil, err
		}
		if found {
			plans = append(plans, describePlan(id, group))
		}
	}
	return plans, nil
}

// describePlan reads a plan's description and limits from its group.
func describePlan(id string, group map[string]any) model.PortalPlan {
	p := model.PortalPlan{ID: id, Name: id}
	p.Description, _ = group["desc"].(string)
	if name, ok := group["name"].(string); ok && name != "" {
		p.Name = name
	}
	plugins, _ := group["plugins"].(map[string]any)
	if req, ok := plugins["limit-req"].(map[string]any); ok {
		if rate, ok := req["rate"].(float64); ok {
			p.RateLimit = int(rate)
		}
	}
	if count, ok := plugins["limit-count"].(map[string]any); ok {
		n, _ := count["count"].(float64)
		switch window, _ := count["time_window"].(float64); {
		case window == 86400:
			p.QuotaDay = int(n)
		case window >= 28*86400 && window <= 31*86400:
			p.QuotaMonth = int(n)
		case window == 1 && p.RateLimit == 0:
			p.RateLimit = int(n)
		}
	}
	return p
}

// planEnvironments are where api's plans must exist: the environments it
// is published to, the default one while it is published nowhere.
func (s *SubscriptionService) planEnvironments(ctx context.Context, api uuid.UUID) ([]uuid.UUID, error) {
	published, err := s.subRepo.PublishedServices(ctx, api)
	if err != nil {
		return nil, err
	}
	var envs []uuid.UUID
	for env := range published {
		envs = append(envs, env)
	}
	if len(envs) == 0 {
		def, err := s.envs.GetDefault(ctx)
		if err != nil || def == nil {
			return nil, fmt.Errorf("no default environment: %v", err)
		}
		envs = append(envs, def.ID)
	}
	slices.SortFunc(envs, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return envs, nil
}

// checkPlans: each plan exists where api's plans must (ErrPlanMissing).
func (s *SubscriptionService) checkPlans(ctx context.Context, api uuid.UUID, plans []string) error {
	if len(plans) == 0 {
		return nil
	}
	envs, err := s.planEnvironments(ctx, api)
	if err != nil {
		return err
	}
	for _, env := range envs {
		client, err := s.clients.GetClient(ctx, env)
		if err != nil || client == nil {
			return fmt.Errorf("no gateway client for environment %s: %v", env, err)
		}
		for _, plan := range plans {
			_, found, err := readValue(ctx, client, "consumer_groups", plan)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("%w: %s in environment %s", ErrPlanMissing, plan, env)
			}
		}
	}
	return nil
}

// checkPortalPlan: sub's plan is still offered, and exists where it must.
func (s *SubscriptionService) checkPortalPlan(ctx context.Context, sub *model.Subscription) error {
	offered, err := s.subRepo.OfferedPlans(ctx, sub.ApiDefinitionID)
	if err != nil {
		return err
	}
	if !slices.Contains(offered, sub.PlanID) {
		return ErrPlanNotOffered
	}
	return s.checkPlans(ctx, sub.ApiDefinitionID, []string{sub.PlanID})
}

// readValue is the stored resource kind/id: found false when there is none.
func readValue(ctx context.Context, client *APISIXClient, kind, id string) (map[string]any, bool, error) {
	raw, err := client.Get(ctx, kind, id)
	var ge *GatewayError
	if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	v, err := consumerValue(raw)
	return v, err == nil, err
}

// RetirePortalConsumers attempts removal immediately after an account
// change commits. The worker owns any remaining or interrupted work.
func (s *SubscriptionService) RetirePortalConsumers(ctx context.Context, owner uuid.UUID) {
	due, err := s.subRepo.RetiredPortalCredentials(ctx, owner)
	if err != nil {
		s.logger.Warn("portal account cleanup left to retry", zap.Error(err))
		return
	}
	s.retryCredentials(ctx, due)
}

// ReconcilePortalConsumers writes the consumers of every portal
// subscription again from the subscription, as after a restore. What fails
// stays marked, to the retry worker.
func (s *SubscriptionService) ReconcilePortalConsumers(ctx context.Context) error {
	if err := s.subRepo.MarkAllPortalCredentials(ctx); err != nil {
		return err
	}
	var failed int
	for {
		due, err := s.subRepo.DuePortalCredentials(ctx)
		if err != nil {
			return err
		}
		// A batch that settles nothing is left to the worker.
		if len(due) == 0 {
			return nil
		}
		if n := s.retryCredentials(ctx, due); n == len(due) {
			failed += n
			return fmt.Errorf("%d portal subscriptions' consumers left to retry", failed)
		}
	}
}

func (s *SubscriptionService) retryCredentials(ctx context.Context, due []uuid.UUID) int {
	var failed int
	for _, id := range due {
		if left, _ := s.reconcileCredential(ctx, id); len(left) > 0 {
			// Move this attempt behind untried work in the bounded queue.
			if err := s.subRepo.DeferPortalCredential(ctx, id); err != nil {
				s.logger.Warn("failed to reschedule portal credential", zap.Error(err))
			}
			failed++
		}
	}
	return failed
}

// reconcileCredential brings the consumers of the portal subscription id
// to what it calls for, in every environment: there, bound to the API's
// service, where it is active with a key and the API published; nowhere
// otherwise. It answers the environments it could not settle (uuid.Nil
// for a failure of them all); the credential stays marked, to the worker,
// until all are. configured are the environments it holds the consumer in
// now, as called for: not those it is taken away from, nor failed ones.
func (s *SubscriptionService) reconcileCredential(ctx context.Context, id uuid.UUID) (failed, configured []uuid.UUID) {
	log := s.logger.With(zap.String("subscription", id.String()))
	unlock, err := s.subRepo.LockPortalCredential(ctx, id)
	if err != nil {
		log.Warn("failed to lock the portal credential", zap.String("reason", adminBackupError(err)))
		return []uuid.UUID{uuid.Nil}, nil
	}
	defer unlock()
	cred, err := s.subRepo.PortalCredential(ctx, id)
	if err != nil || cred == nil {
		if err != nil {
			log.Warn("failed to read the portal credential", zap.Error(err))
			return []uuid.UUID{uuid.Nil}, nil
		}
		return nil, nil
	}
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		log.Warn("failed to read the subscription", zap.Error(err))
		return []uuid.UUID{uuid.Nil}, nil
	}
	var key string
	unreadable := false
	wanted := map[uuid.UUID]string{}
	if sub != nil && sub.Status == model.SubscriptionActive && cred.KeySealed != "" {
		if key, err = s.openKey(cred.KeySealed); err != nil {
			unreadable = true
			log.Warn("the portal key cannot be opened: its consumers are taken away", zap.Error(err))
		} else if wanted, err = s.subRepo.PublishedServices(ctx, sub.ApiDefinitionID); err != nil {
			log.Warn("failed to read where the API is published", zap.Error(err))
			return []uuid.UUID{uuid.Nil}, nil
		}
	}
	envs, err := s.envs.List(ctx)
	if err != nil {
		log.Warn("failed to list the environments", zap.Error(err))
		return []uuid.UUID{uuid.Nil}, nil
	}
	for _, env := range envs {
		service, present := wanted[env.ID]
		var desired map[string]any
		if present && key != "" {
			desired = portalConsumer(cred.Consumer, sub, service, key)
		}
		if err := s.settleConsumer(ctx, env.ID, cred.Consumer, desired); err != nil {
			failed = append(failed, env.ID)
			log.Warn("failed to reconcile the portal consumer",
				zap.String("environment", env.ID.String()), zap.String("reason", adminBackupError(err)))
		} else if desired != nil {
			configured = append(configured, env.ID)
		}
	}
	// Keep the key sealed and queued while the backend cannot open it.
	if unreadable && len(failed) == 0 {
		failed = append(failed, uuid.Nil)
	}
	if len(failed) > 0 {
		return failed, configured
	}
	if sub == nil {
		err = s.subRepo.DeletePortalCredential(ctx, id, cred.Version)
	} else {
		err = s.subRepo.PortalCredentialReconciled(ctx, id, cred.Version)
	}
	if err != nil {
		log.Warn("failed to record the portal credential reconciled", zap.Error(err))
	}
	return nil, configured
}

// portalConsumer is the consumer of sub in an environment where its API's
// routes belong to service.
func portalConsumer(name string, sub *model.Subscription, service, key string) map[string]any {
	return map[string]any{
		"username": name,
		"desc":     "Developer portal subscription",
		"group_id": sub.PlanID,
		"labels": map[string]any{
			portalServiceLabel:      service,
			portalSubscriptionLabel: sub.ID.String(),
		},
		"plugins": map[string]any{"key-auth": map[string]any{"key": key}},
	}
}

// settleConsumer makes the consumer name in env desired, or removes it
// when desired is nil. One already as desired is not written again. When
// it cannot be written it is removed, so a key it held is not kept.
func (s *SubscriptionService) settleConsumer(ctx context.Context, env uuid.UUID, name string, desired map[string]any) error {
	client, err := s.clients.GetClient(ctx, env)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	if err != nil {
		return err
	}
	ctx = portalWrites(ctx)
	current, found, err := readValue(ctx, client, "consumers", name)
	if err != nil {
		return err
	}
	remove := func() error {
		err := client.Delete(ctx, "consumers", name)
		var ge *GatewayError
		if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	if desired == nil {
		if !found {
			return nil
		}
		return remove()
	}
	if found && sameConsumer(current, desired) {
		return nil
	}
	body, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	if _, err := client.Update(ctx, "consumers", name, body); err != nil {
		if found {
			if rerr := remove(); rerr != nil {
				return errors.Join(err, rerr)
			}
		}
		return err
	}
	return nil
}

// sameConsumer: current holds what desired sets (times and ids aside).
func sameConsumer(current, desired map[string]any) bool {
	normal := func(v any) any {
		raw, _ := json.Marshal(v)
		var out any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	for k, want := range desired {
		if !reflect.DeepEqual(normal(current[k]), normal(want)) {
			return false
		}
	}
	for k := range current {
		switch k {
		case "id", "create_time", "update_time":
		default:
			if _, ok := desired[k]; !ok {
				return false
			}
		}
	}
	return true
}
