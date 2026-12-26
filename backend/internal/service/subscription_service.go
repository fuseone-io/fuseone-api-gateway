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

// Approve activates a subscription and syncs the consumer's group_id in APISIX.
func (s *SubscriptionService) Approve(ctx context.Context, id uuid.UUID, approvedBy uuid.UUID) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, fmt.Errorf("subscription not found")
	}
	if sub.Status != model.SubscriptionPending {
		return nil, fmt.Errorf("subscription is not pending (current: %s)", sub.Status)
	}

	if err := s.subRepo.SetApproved(ctx, id, approvedBy); err != nil {
		return nil, fmt.Errorf("approving subscription: %w", err)
	}

	// Give the consumer its plan where the API is deployed
	s.applyPlan(ctx, sub)

	return s.subRepo.GetByID(ctx, id)
}

// Reject revokes a pending subscription.
func (s *SubscriptionService) Reject(ctx context.Context, id uuid.UUID, notes string) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, fmt.Errorf("subscription not found")
	}
	if sub.Status != model.SubscriptionPending {
		return nil, fmt.Errorf("subscription is not pending (current: %s)", sub.Status)
	}

	if err := s.subRepo.SetRevoked(ctx, id, notes); err != nil {
		return nil, fmt.Errorf("rejecting subscription: %w", err)
	}
	return s.subRepo.GetByID(ctx, id)
}

// Suspend suspends an active subscription.
func (s *SubscriptionService) Suspend(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, fmt.Errorf("subscription not found")
	}
	if sub.Status != model.SubscriptionActive {
		return nil, fmt.Errorf("subscription is not active (current: %s)", sub.Status)
	}

	if err := s.subRepo.SetSuspended(ctx, id); err != nil {
		return nil, fmt.Errorf("suspending subscription: %w", err)
	}

	// Take the plan away where no other active subscription still gives it
	s.releasePlan(ctx, sub)
	return s.subRepo.GetByID(ctx, id)
}

// Revoke revokes an active or suspended subscription and optionally removes the consumer's group_id.
func (s *SubscriptionService) Revoke(ctx context.Context, id uuid.UUID, notes string) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, fmt.Errorf("subscription not found")
	}
	if sub.Status != model.SubscriptionActive && sub.Status != model.SubscriptionSuspended {
		return nil, fmt.Errorf("subscription must be active or suspended to revoke (current: %s)", sub.Status)
	}

	if err := s.subRepo.SetRevoked(ctx, id, notes); err != nil {
		return nil, fmt.Errorf("revoking subscription: %w", err)
	}

	// Take the plan away where no other active subscription of the
	// consumer to it still needs it (a suspended one has none left)
	s.releasePlan(ctx, sub)

	return s.subRepo.GetByID(ctx, id)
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
// recording where it did.
func (s *SubscriptionService) applyPlan(ctx context.Context, sub *model.Subscription) {
	if sub.PlanID == "" {
		return
	}
	envs, err := s.targets(ctx, sub.ApiDefinitionID)
	if err != nil {
		s.logger.Warn("failed to find where the API is deployed", zap.Error(err))
		return
	}
	var granted []uuid.UUID
	for _, env := range envs {
		if s.setGroup(ctx, env, sub.ConsumerUsername, func(group string) (string, bool) {
			return sub.PlanID, group != sub.PlanID
		}) == groupSet {
			granted = append(granted, env)
		}
	}
	if len(granted) > 0 {
		if err := s.subRepo.AddGranted(ctx, sub.ID, granted); err != nil {
			s.logger.Warn("failed to record where the plan was given", zap.Error(err))
		}
	}
}

// grants are the environments where sub's plan is, or may be, given: where
// it was given, and where the API is deployed now.
func (s *SubscriptionService) grants(ctx context.Context, sub *model.Subscription) ([]uuid.UUID, error) {
	envs, err := s.targets(ctx, sub.ApiDefinitionID)
	if err != nil {
		return nil, err
	}
	granted, err := s.subRepo.GrantedEnvironments(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	for _, env := range granted {
		if !slices.Contains(envs, env) {
			envs = append(envs, env)
		}
	}
	return envs, nil
}

// releasePlan takes sub's plan away from its consumer in each environment
// where sub gave it and no other active subscription to the plan gives it.
// Run again it changes nothing.
func (s *SubscriptionService) releasePlan(ctx context.Context, sub *model.Subscription) {
	if sub.PlanID == "" {
		return
	}
	envs, err := s.grants(ctx, sub)
	if err != nil {
		s.logger.Warn("failed to find where the plan was given", zap.Error(err))
		return
	}
	active, err := s.subRepo.List(ctx, sub.ConsumerUsername, nil, model.SubscriptionActive)
	if err != nil {
		s.logger.Warn("failed to list active subscriptions", zap.Error(err))
		return
	}
	needed := map[uuid.UUID]bool{}
	for _, other := range active {
		if other.ID == sub.ID || other.PlanID != sub.PlanID {
			continue
		}
		others, err := s.grants(ctx, &other)
		if err != nil {
			s.logger.Warn("failed to find where the plan was given", zap.Error(err))
			return // keep the plan rather than take it away wrongly
		}
		for _, env := range others {
			needed[env] = true
		}
	}
	var released []uuid.UUID
	for _, env := range envs {
		if needed[env] {
			continue // the other subscription keeps it given there
		}
		// a group from another plan is not this subscription's to remove
		if s.setGroup(ctx, env, sub.ConsumerUsername, func(group string) (string, bool) {
			return "", group == sub.PlanID
		}) != groupFailed {
			released = append(released, env)
		}
	}
	if len(released) > 0 {
		if err := s.subRepo.RemoveGranted(ctx, sub.ID, released); err != nil {
			s.logger.Warn("failed to record where the plan was taken away", zap.Error(err))
		}
	}
}

// groupOutcome is what setGroup did.
type groupOutcome int

const (
	// groupSet: the consumer's group_id is as asked.
	groupSet groupOutcome = iota
	// groupNoConsumer: the environment has no such consumer.
	groupNoConsumer
	// groupFailed: it could not be read or written.
	groupFailed
)

// setGroup sets the consumer's group_id in env to what change returns for
// the current one, when it says to. An environment without the consumer is
// left alone.
func (s *SubscriptionService) setGroup(ctx context.Context, env uuid.UUID, username string, change func(string) (string, bool)) groupOutcome {
	log := s.logger.With(zap.String("environment", env.String()), zap.String("consumer", username))
	if err := s.updateGroup(ctx, env, username, change); err != nil {
		var ge *GatewayError
		if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
			log.Info("consumer not in this environment, its group_id is left alone")
			return groupNoConsumer
		}
		log.Warn("failed to sync consumer group_id", zap.Error(err))
		return groupFailed
	}
	return groupSet
}

func (s *SubscriptionService) updateGroup(ctx context.Context, env uuid.UUID, username string, change func(string) (string, bool)) error {
	client, err := s.clients.GetClient(ctx, env)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	if err != nil {
		return fmt.Errorf("getting the Admin API client: %w", err)
	}

	consumerData, err := client.Get(ctx, "consumers", username)
	if err != nil {
		return fmt.Errorf("getting consumer %s: %w", username, err)
	}
	// a read answers {"key", "value"}: the consumer is its value
	var read struct {
		Value map[string]any `json:"value"`
	}
	if err := json.Unmarshal(consumerData, &read); err != nil {
		return fmt.Errorf("parsing consumer data: %w", err)
	}
	consumer := read.Value
	if consumer == nil {
		return fmt.Errorf("consumer %s: the Admin API answered no value", username)
	}
	current, _ := consumer["group_id"].(string)
	groupID, ok := change(current)
	if !ok {
		return nil
	}
	if groupID != "" {
		consumer["group_id"] = groupID
	} else {
		delete(consumer, "group_id")
	}

	// Remove read-only fields
	delete(consumer, "create_time")
	delete(consumer, "update_time")

	updated, err := json.Marshal(consumer)
	if err != nil {
		return fmt.Errorf("marshaling consumer data: %w", err)
	}
	if _, err := client.Update(ctx, "consumers", username, updated); err != nil {
		return fmt.Errorf("updating consumer %s: %w", username, err)
	}
	s.logger.Info("synced consumer group_id",
		zap.String("environment", env.String()),
		zap.String("consumer", username),
		zap.String("group_id", groupID))
	return nil
}

// Reactivate makes a suspended subscription active again, giving its plan
// back where the API is deployed.
func (s *SubscriptionService) Reactivate(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	sub, err := s.subRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, fmt.Errorf("subscription not found")
	}
	if sub.Status != model.SubscriptionSuspended {
		return nil, fmt.Errorf("subscription is not suspended (current: %s)", sub.Status)
	}
	if err := s.subRepo.SetReactivated(ctx, id); err != nil {
		return nil, fmt.Errorf("reactivating subscription: %w", err)
	}
	s.applyPlan(ctx, sub)
	return s.subRepo.GetByID(ctx, id)
}
