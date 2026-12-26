// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// SubscriptionDeployments tells where an API definition is deployed.
type SubscriptionDeployments interface {
	ListByAPI(ctx context.Context, apiDefID uuid.UUID) ([]model.ApiDeployment, error)
}

// SubscriptionEnvironments gives the default environment.
type SubscriptionEnvironments interface {
	GetDefault(ctx context.Context) (*model.Environment, error)
}

// SubscriptionClients gives an environment's Admin API client.
type SubscriptionClients interface {
	GetClient(ctx context.Context, env uuid.UUID) (*APISIXClient, error)
}

// SubscriptionService manages subscriptions, and the consumer groups
// (plans) they give consumers in the environments their API is deployed to.
type SubscriptionService struct {
	subRepo     *repository.SubscriptionRepository
	deployments SubscriptionDeployments
	envs        SubscriptionEnvironments
	clients     SubscriptionClients
	logger      *zap.Logger
}

func NewSubscriptionService(
	subRepo *repository.SubscriptionRepository,
	deployments SubscriptionDeployments,
	envs SubscriptionEnvironments,
	clients SubscriptionClients,
	logger *zap.Logger,
) *SubscriptionService {
	return &SubscriptionService{
		subRepo:     subRepo,
		deployments: deployments,
		envs:        envs,
		clients:     clients,
		logger:      logger,
	}
}

// Create inserts a new subscription with pending status.
func (s *SubscriptionService) Create(ctx context.Context, req *model.CreateSubscriptionRequest, requestedBy uuid.UUID) (*model.Subscription, error) {
	sub := &model.Subscription{
		ConsumerUsername: req.ConsumerUsername,
		ApiDefinitionID:  req.ApiDefinitionID,
		PlanID:           req.PlanID,
		Status:           model.SubscriptionPending,
		RequestedBy:      &requestedBy,
		Notes:            req.Notes,
	}

	if err := s.subRepo.Create(ctx, sub); err != nil {
		return nil, fmt.Errorf("creating subscription: %w", err)
	}
	return sub, nil
}

// PlanSyncError: the subscription's status changed, but the consumer's
// group could not be reconciled in Failed environments. What is left
// pending there is settled by the same transition again, or every minute
// by RetryReleases.
type PlanSyncError struct {
	Releasing bool
	Failed    []uuid.UUID
}

func (e *PlanSyncError) Error() string {
	what := "given"
	if e.Releasing {
		what = "taken away"
	}
	return fmt.Sprintf("the plan could not be %s in %d environment(s)", what, len(e.Failed))
}

// load is the subscription id names.
func (s *SubscriptionService) load(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, fmt.Errorf("subscription not found")
	}
	return sub, nil
}

// transitionError tells a transition another one won.
func transitionError(err error, want string) error {
	if errors.Is(err, repository.ErrSubscriptionState) {
		return fmt.Errorf("subscription is no longer %s: its status changed meanwhile", want)
	}
	return err
}

// synced reconciles sub's consumer after a transition, and answers it.
func (s *SubscriptionService) synced(ctx context.Context, sub *model.Subscription, releasing bool) (*model.Subscription, error) {
	failed := s.reconcileFor(ctx, sub)
	got, err := s.subRepo.GetByID(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	if len(failed) > 0 {
		return got, &PlanSyncError{Releasing: releasing, Failed: failed}
	}
	return got, nil
}

// Approve activates a pending subscription, giving its plan where the API
// is deployed.
func (s *SubscriptionService) Approve(ctx context.Context, id uuid.UUID, approvedBy uuid.UUID) (*model.Subscription, error) {
	sub, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub.Status != model.SubscriptionPending {
		return nil, fmt.Errorf("subscription is not pending (current: %s)", sub.Status)
	}
	if err := s.subRepo.SetApproved(ctx, id, approvedBy); err != nil {
		return nil, transitionError(err, "pending")
	}
	return s.synced(ctx, sub, false)
}

// Reject revokes a pending subscription.
func (s *SubscriptionService) Reject(ctx context.Context, id uuid.UUID, notes string) (*model.Subscription, error) {
	sub, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub.Status != model.SubscriptionPending {
		return nil, fmt.Errorf("subscription is not pending (current: %s)", sub.Status)
	}
	if err := s.subRepo.SetRevoked(ctx, id, notes, model.SubscriptionPending); err != nil {
		return nil, transitionError(err, "pending")
	}
	return s.subRepo.GetByID(ctx, id)
}

// Suspend suspends an active subscription, taking its plan away where no
// other active subscription gives it. On a suspended one it settles what
// is left pending.
func (s *SubscriptionService) Suspend(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	sub, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	switch sub.Status {
	case model.SubscriptionSuspended:
	case model.SubscriptionActive:
		if err := s.subRepo.SetSuspended(ctx, id); err != nil {
			return nil, transitionError(err, "active")
		}
	default:
		return nil, fmt.Errorf("subscription is not active (current: %s)", sub.Status)
	}
	return s.synced(ctx, sub, true)
}

// Revoke revokes an active or suspended subscription, taking its plan away
// where no other active subscription gives it. On a revoked one whose plan
// is still managed somewhere it settles what is left pending.
func (s *SubscriptionService) Revoke(ctx context.Context, id uuid.UUID, notes string) (*model.Subscription, error) {
	sub, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	switch sub.Status {
	case model.SubscriptionRevoked:
		granted, err := s.subRepo.GrantedEnvironments(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(granted) == 0 {
			return nil, fmt.Errorf("subscription must be active or suspended to revoke (current: %s)", sub.Status)
		}
	case model.SubscriptionActive, model.SubscriptionSuspended:
		if err := s.subRepo.SetRevoked(ctx, id, notes, model.SubscriptionActive, model.SubscriptionSuspended); err != nil {
			return nil, transitionError(err, "active or suspended")
		}
	default:
		return nil, fmt.Errorf("subscription must be active or suspended to revoke (current: %s)", sub.Status)
	}
	return s.synced(ctx, sub, true)
}

// Reactivate makes a suspended subscription active again, giving its plan
// back where the API is deployed.
func (s *SubscriptionService) Reactivate(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	sub, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub.Status != model.SubscriptionSuspended {
		return nil, fmt.Errorf("subscription is not suspended (current: %s)", sub.Status)
	}
	if err := s.subRepo.SetReactivated(ctx, id); err != nil {
		return nil, transitionError(err, "suspended")
	}
	return s.synced(ctx, sub, false)
}

// RetryReleases settles the consumers' groups left pending: a release or a
// write that failed, or whose outcome is unknown.
func (s *SubscriptionService) RetryReleases(ctx context.Context) error {
	pending, err := s.subRepo.PendingGrants(ctx)
	if err != nil {
		return err
	}
	for _, p := range pending {
		_ = s.reconcile(ctx, p.Consumer, p.Environment)
	}
	return nil
}

// StartReleaseRetries runs RetryReleases every interval until ctx ends.
func (s *SubscriptionService) StartReleaseRetries(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.RetryReleases(ctx); err != nil && ctx.Err() == nil {
					s.logger.Warn("failed to retry plan releases", zap.Error(err))
				}
			}
		}
	}()
}

// List returns subscriptions with optional filters.
func (s *SubscriptionService) List(ctx context.Context, consumerUsername string, apiDefID *uuid.UUID, status string) ([]model.Subscription, error) {
	return s.subRepo.List(ctx, consumerUsername, apiDefID, status)
}

// GetByID returns a single subscription.
func (s *SubscriptionService) GetByID(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	return s.subRepo.GetByID(ctx, id)
}

// targets are the environments where a subscription to apiDefID gives its
// plan: those the API is deployed to, the default one if none yet.
func (s *SubscriptionService) targets(ctx context.Context, apiDefID uuid.UUID) ([]uuid.UUID, error) {
	deployments, err := s.deployments.ListByAPI(ctx, apiDefID)
	if err != nil {
		return nil, err
	}
	var envs []uuid.UUID
	for _, d := range deployments {
		if !slices.Contains(envs, d.EnvironmentID) {
			envs = append(envs, d.EnvironmentID)
		}
	}
	if len(envs) > 0 {
		return envs, nil
	}
	def, err := s.envs.GetDefault(ctx)
	if err != nil {
		return nil, err
	}
	if def == nil {
		return nil, fmt.Errorf("no default environment")
	}
	return []uuid.UUID{def.ID}, nil
}

// reconcileFor reconciles sub's consumer where sub's plan is to be given
// and where the consumer has a managed group: the environments it could
// not.
func (s *SubscriptionService) reconcileFor(ctx context.Context, sub *model.Subscription) (failed []uuid.UUID) {
	if sub.PlanID == "" {
		return nil
	}
	envs, err := s.targets(ctx, sub.ApiDefinitionID)
	if err != nil {
		s.logger.Warn("failed to find where the API is deployed", zap.String("subscription", sub.ID.String()), zap.Error(err))
		failed = append(failed, uuid.Nil)
	}
	managed, err := s.subRepo.GrantEnvironments(ctx, sub.ConsumerUsername)
	if err != nil {
		s.logger.Warn("failed to read the consumer's managed groups", zap.String("subscription", sub.ID.String()), zap.Error(err))
		failed = append(failed, uuid.Nil)
	}
	for _, env := range managed {
		if !slices.Contains(envs, env) {
			envs = append(envs, env)
		}
	}
	for _, env := range envs {
		if err := s.reconcile(ctx, sub.ConsumerUsername, env); err != nil {
			failed = append(failed, env)
		}
	}
	return failed
}

// reconcile brings the consumer's group in env to what its subscriptions
// want now, one caller at a time across replicas: the plan of its active
// subscription there, given if missing; a managed group no longer wanted,
// taken away; a group set by hand, left alone. A write is recorded as
// pending before it is made, and settled after: one whose outcome is
// unknown is settled against the gateway by the next reconciliation.
func (s *SubscriptionService) reconcile(ctx context.Context, consumer string, env uuid.UUID) error {
	log := s.logger.With(zap.String("environment", env.String()), zap.String("consumer", consumer))
	unlock, err := s.subRepo.LockGrants(ctx, consumer, env)
	if err != nil {
		log.Warn("failed to lock the consumer's group", zap.Error(err))
		return err
	}
	defer unlock()
	for range 3 {
		err = s.reconcileOnce(ctx, consumer, env)
		if !errors.Is(err, errGroupChanged) {
			break
		}
	}
	if err != nil {
		log.Warn("failed to reconcile the consumer's group", zap.String("reason", adminBackupError(err)))
	}
	return err
}

func (s *SubscriptionService) reconcileOnce(ctx context.Context, consumer string, env uuid.UUID) error {
	desired, err := s.subRepo.DesiredPlan(ctx, consumer, env)
	if err != nil {
		return err
	}
	grant, err := s.subRepo.Grant(ctx, env, consumer)
	if err != nil {
		return err
	}
	if desired == "" && grant == nil {
		return nil // nothing wanted, nothing managed: a group set by hand stays
	}
	// left pending until settled
	pending := func(cause error) error {
		if grant != nil {
			if err := s.subRepo.MarkGrantPending(ctx, env, consumer); err != nil {
				return err
			}
		}
		return cause
	}
	client, err := s.clients.GetClient(ctx, env)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	if err != nil {
		return pending(err)
	}
	current, found, err := readGroup(ctx, client, consumer)
	if err != nil {
		return pending(err)
	}
	if !found {
		// no consumer here: nothing to give, nothing left to take away
		if grant != nil {
			return s.subRepo.DeleteGrant(ctx, env, consumer)
		}
		return nil
	}
	switch {
	case desired != "" && current == desired:
		if grant != nil && (grant.Plan != desired || grant.Pending) {
			return s.subRepo.PutGrant(ctx, env, consumer, desired, false)
		}
		return nil // managed already, or set by hand
	case desired != "":
		if err := s.subRepo.PutGrant(ctx, env, consumer, desired, true); err != nil {
			return err
		}
		if err := writeGroup(ctx, client, consumer, current, desired); err != nil {
			return err // the grant stays pending, to settle against the gateway
		}
		return s.subRepo.PutGrant(ctx, env, consumer, desired, false)
	case current != grant.Plan:
		// changed by hand since: no longer this plan's group to take away
		return s.subRepo.DeleteGrant(ctx, env, consumer)
	default:
		if err := pending(nil); err != nil {
			return err
		}
		if err := writeGroup(ctx, client, consumer, current, ""); err != nil {
			return err
		}
		return s.subRepo.DeleteGrant(ctx, env, consumer)
	}
}

// readGroup is the consumer's group_id in the client's environment: found
// false when there is no such consumer.
func readGroup(ctx context.Context, client *APISIXClient, username string) (string, bool, error) {
	if client.store != nil {
		return client.store.consumerGroup(ctx, username)
	}
	data, err := client.Get(ctx, "consumers", username)
	if err != nil {
		var ge *GatewayError
		if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
			return "", false, nil
		}
		return "", false, err
	}
	consumer, err := consumerValue(data)
	if err != nil {
		return "", false, err
	}
	group, _ := consumer["group_id"].(string)
	return group, true, nil
}

// consumerValue is the consumer of an Admin API read: {"key", "value"}.
func consumerValue(data json.RawMessage) (map[string]any, error) {
	var read struct {
		Value map[string]any `json:"value"`
	}
	if err := json.Unmarshal(data, &read); err != nil || read.Value == nil {
		return nil, errors.New("the Admin API answered no consumer")
	}
	return read.Value, nil
}

// writeGroup sets the consumer's group_id to group ("" removes it) when it
// is still expect: errGroupChanged when it is not, the consumer gone
// included. On fuseone-gw this is one store transaction. APISIX's Admin API
// has no conditional write for consumers: the consumer is read again and
// written back, an edit made in between by hand being overwritten.
func writeGroup(ctx context.Context, client *APISIXClient, username, expect, group string) error {
	if client.store != nil {
		err := client.store.setConsumerGroup(ctx, username, expect, group)
		if errors.Is(err, errNoConsumer) {
			return errGroupChanged
		}
		return err
	}
	data, err := client.Get(ctx, "consumers", username)
	if err != nil {
		var ge *GatewayError
		if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
			return errGroupChanged
		}
		return err
	}
	consumer, err := consumerValue(data)
	if err != nil {
		return err
	}
	if current, _ := consumer["group_id"].(string); current != expect {
		return errGroupChanged
	}
	if group != "" {
		consumer["group_id"] = group
	} else {
		delete(consumer, "group_id")
	}
	delete(consumer, "create_time")
	delete(consumer, "update_time")
	body, err := json.Marshal(consumer)
	if err != nil {
		return err
	}
	_, err = client.Update(ctx, "consumers", username, body)
	return err
}
