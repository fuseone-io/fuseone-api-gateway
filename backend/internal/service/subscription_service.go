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

// PlanSyncError: the subscription's status changed, but its plan could not
// be given or taken away in Failed environments. A release left to make is
// retried (RetryReleases, or the same transition again); a plan not given
// is given again by a reactivation.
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

// syncResult is the subscription after a transition, with the sync's error.
func (s *SubscriptionService) syncResult(ctx context.Context, id uuid.UUID, failed []uuid.UUID, releasing bool) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(failed) > 0 {
		return sub, &PlanSyncError{Releasing: releasing, Failed: failed}
	}
	return sub, nil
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
	return s.syncResult(ctx, id, s.applyPlan(ctx, sub), false)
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
// other active subscription gives it. On a suspended one it retries the
// releases left to make.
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
	return s.syncResult(ctx, id, s.releasePlan(ctx, sub), true)
}

// Revoke revokes an active or suspended subscription, taking its plan away
// where no other active subscription gives it. On a revoked one it retries
// the releases left to make.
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
	return s.syncResult(ctx, id, s.releasePlan(ctx, sub), true)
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
	return s.syncResult(ctx, id, s.applyPlan(ctx, sub), false)
}

// RetryReleases takes away the plans of subscriptions no longer active
// where a release failed before.
func (s *SubscriptionService) RetryReleases(ctx context.Context) error {
	pending, err := s.subRepo.PendingReleases(ctx)
	if err != nil {
		return err
	}
	for _, p := range pending {
		s.releaseGrant(ctx, &p.Subscription, p.Environment)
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

// applyPlan gives sub's plan to its consumer where the API is deployed,
// recording a grant where it did: the environments it could not.
func (s *SubscriptionService) applyPlan(ctx context.Context, sub *model.Subscription) (failed []uuid.UUID) {
	if sub.PlanID == "" {
		return nil
	}
	envs, err := s.targets(ctx, sub.ApiDefinitionID)
	if err != nil {
		s.logger.Warn("failed to find where the API is deployed", zap.String("subscription", sub.ID.String()), zap.Error(err))
		return []uuid.UUID{uuid.Nil} // nowhere given, environments unknown
	}
	for _, env := range envs {
		active, err := s.applyIn(ctx, sub, env)
		if err != nil {
			failed = append(failed, env)
		}
		if !active {
			break // another transition won: nothing more to give
		}
	}
	return failed
}

// applyIn gives sub's plan in env, one subscription of the consumer at a
// time there: false when sub is no longer active.
func (s *SubscriptionService) applyIn(ctx context.Context, sub *model.Subscription, env uuid.UUID) (bool, error) {
	log := s.logger.With(zap.String("subscription", sub.ID.String()), zap.String("environment", env.String()))
	unlock, err := s.subRepo.LockGrants(ctx, sub.ConsumerUsername, env)
	if err != nil {
		log.Warn("failed to lock the consumer's grants", zap.Error(err))
		return true, err
	}
	defer unlock()
	// recorded first: a release that follows finds it, and a subscription
	// no longer active gives nothing
	active, err := s.subRepo.GrantIfActive(ctx, sub.ID, env)
	if err != nil {
		log.Warn("failed to record the grant", zap.Error(err))
		return true, err
	}
	if !active {
		return false, nil
	}
	outcome, err := s.setGroup(ctx, env, sub.ConsumerUsername, func(group string) (string, bool) {
		return sub.PlanID, group != sub.PlanID
	})
	keep := false
	switch outcome {
	case groupWritten:
		keep = true
	case groupUnchanged:
		// the plan's group is there: held with another subscription, or
		// set by hand (not this subscription's to take away)
		others, cerr := s.subRepo.OtherActiveGrants(ctx, sub.ConsumerUsername, sub.PlanID, env, sub.ID)
		if cerr != nil {
			err = cerr
		}
		keep = cerr == nil && others > 0
	case groupNoConsumer:
	case groupFailed:
	}
	if !keep {
		if uerr := s.subRepo.Ungrant(ctx, sub.ID, env); uerr != nil {
			log.Warn("failed to remove the grant", zap.Error(uerr))
		}
	}
	return true, err
}

// releasePlan takes sub's plan away where its grants are: the environments
// where it could not. Run again it changes nothing.
func (s *SubscriptionService) releasePlan(ctx context.Context, sub *model.Subscription) (failed []uuid.UUID) {
	if sub.PlanID == "" {
		return nil
	}
	envs, err := s.subRepo.GrantedEnvironments(ctx, sub.ID)
	if err != nil {
		s.logger.Warn("failed to read the subscription's grants", zap.String("subscription", sub.ID.String()), zap.Error(err))
		return []uuid.UUID{uuid.Nil}
	}
	for _, env := range envs {
		if err := s.releaseGrant(ctx, sub, env); err != nil {
			failed = append(failed, env)
		}
	}
	return failed
}

// releaseGrant ends sub's grant in env, taking the plan's group away from
// the consumer when no other active subscription holds it there. A grant
// whose release fails is kept, to retry.
func (s *SubscriptionService) releaseGrant(ctx context.Context, sub *model.Subscription, env uuid.UUID) error {
	log := s.logger.With(zap.String("subscription", sub.ID.String()), zap.String("environment", env.String()))
	unlock, err := s.subRepo.LockGrants(ctx, sub.ConsumerUsername, env)
	if err != nil {
		log.Warn("failed to lock the consumer's grants", zap.Error(err))
		return err
	}
	defer unlock()
	status, err := s.subRepo.Status(ctx, sub.ID)
	if err != nil {
		return err
	}
	if status == model.SubscriptionActive {
		return nil // reactivated meanwhile: the grant is its again
	}
	others, err := s.subRepo.OtherActiveGrants(ctx, sub.ConsumerUsername, sub.PlanID, env, sub.ID)
	if err != nil {
		return err
	}
	if others == 0 {
		// a group from another plan is not this subscription's to remove
		outcome, err := s.setGroup(ctx, env, sub.ConsumerUsername, func(group string) (string, bool) {
			return "", group == sub.PlanID
		})
		if outcome == groupFailed {
			return err
		}
	}
	return s.subRepo.Ungrant(ctx, sub.ID, env)
}

// groupOutcome is what setGroup did.
type groupOutcome int

const (
	// groupWritten: the consumer's group_id was changed.
	groupWritten groupOutcome = iota
	// groupUnchanged: it was already as asked.
	groupUnchanged
	// groupNoConsumer: the environment has no such consumer.
	groupNoConsumer
	// groupFailed: it could not be read or written.
	groupFailed
)

// setGroup sets the consumer's group_id in env to what change returns for
// the current one, when it says to. On fuseone-gw the group is read,
// decided and written in one store transaction; on APISIX, whose Admin
// API has no conditional write for consumers, it is read and written back.
// Errors are logged by operation and status only: the Admin API can repeat
// the consumer, credentials included, in its answer.
func (s *SubscriptionService) setGroup(ctx context.Context, env uuid.UUID, username string, change func(string) (string, bool)) (groupOutcome, error) {
	log := s.logger.With(zap.String("environment", env.String()), zap.String("consumer", username))
	client, err := s.clients.GetClient(ctx, env)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	if err != nil {
		log.Warn("failed to get the Admin API client", zap.String("reason", adminBackupError(err)))
		return groupFailed, err
	}
	var outcome groupOutcome
	var step string
	if client.store != nil {
		step = "write"
		outcome, err = storeGroup(ctx, client.store, username, change)
	} else {
		outcome, step, err = adminGroup(ctx, client, username, change)
	}
	switch outcome {
	case groupNoConsumer:
		log.Info("consumer not in this environment, its group_id is left alone")
	case groupFailed:
		log.Warn("failed to sync consumer group_id", zap.String("step", step), zap.String("reason", adminBackupError(err)))
	case groupWritten:
		log.Info("synced consumer group_id")
	}
	return outcome, err
}

func storeGroup(ctx context.Context, store *storeAdmin, username string, change func(string) (string, bool)) (groupOutcome, error) {
	err := store.setConsumerGroup(ctx, username, change)
	switch {
	case err == nil:
		return groupWritten, nil
	case errors.Is(err, errNoConsumer):
		return groupNoConsumer, nil
	case errors.Is(err, errGroupUnchanged):
		return groupUnchanged, nil
	}
	return groupFailed, err
}

func adminGroup(ctx context.Context, client *APISIXClient, username string, change func(string) (string, bool)) (groupOutcome, string, error) {
	data, err := client.Get(ctx, "consumers", username)
	if err != nil {
		var ge *GatewayError
		if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
			return groupNoConsumer, "read", nil
		}
		return groupFailed, "read", err
	}
	// a read answers {"key", "value"}: the consumer is its value
	var read struct {
		Value map[string]any `json:"value"`
	}
	if err := json.Unmarshal(data, &read); err != nil || read.Value == nil {
		return groupFailed, "read", errors.New("the Admin API answered no consumer")
	}
	consumer := read.Value
	current, _ := consumer["group_id"].(string)
	group, ok := change(current)
	if !ok {
		return groupUnchanged, "", nil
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
		return groupFailed, "write", err
	}
	if _, err := client.Update(ctx, "consumers", username, body); err != nil {
		return groupFailed, "write", err
	}
	return groupWritten, "", nil
}
