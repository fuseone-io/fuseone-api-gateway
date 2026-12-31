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

// SubscriptionEnvironments gives the default environment, and all of them.
type SubscriptionEnvironments interface {
	GetDefault(ctx context.Context) (*model.Environment, error)
	List(ctx context.Context) ([]model.Environment, error)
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
	// crypto seals the portal subscriptions' keys (WithPortalKeys).
	crypto *CryptoService
	// observer tells whether the gateways took an issued key
	// (WithCapabilities), within confirmWait, read every confirmEvery.
	observer                  CapabilityObserver
	confirmWait, confirmEvery time.Duration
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
//
// Manual: environments where the plan was not given because the consumer
// has another group there, set by hand and left as it is (told on approval
// and reactivation only).
//
// Portal: the subscription is a portal one; Failed are the environments
// where its consumer could not be given or taken away.
type PlanSyncError struct {
	Releasing bool
	Portal    bool
	Failed    []uuid.UUID
	Manual    []uuid.UUID
}

func (e *PlanSyncError) Error() string {
	if e.Portal {
		what := "given"
		if e.Releasing {
			what = "taken away"
		}
		return fmt.Sprintf("the subscription's key could not be %s in %d environment(s): retried every minute", what, len(e.Failed))
	}
	if len(e.Failed) == 0 {
		return fmt.Sprintf("the plan was not given in %d environment(s): the consumer has a group set by hand there", len(e.Manual))
	}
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
	if sub.Origin == model.SubscriptionFromPortal {
		failed, _ := s.reconcileCredential(ctx, sub.ID)
		got, err := s.subRepo.GetByID(ctx, sub.ID)
		if err != nil {
			return nil, err
		}
		if len(failed) > 0 {
			return got, &PlanSyncError{Releasing: releasing, Portal: true, Failed: failed}
		}
		return got, nil
	}
	failed, manual := s.reconcileFor(ctx, sub)
	got, err := s.subRepo.GetByID(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	if releasing {
		manual = nil // a group set by hand is the operator's to take away
	} else if len(manual) > 0 {
		// told only where this subscription gives its plan
		// (the transition happened whatever this read gives: on failure the
		// notice is left out, not the answer)
		targets, terr := s.targets(ctx, sub.ApiDefinitionID)
		if terr != nil {
			s.logger.Warn("failed to find where the API is deployed", zap.String("subscription", sub.ID.String()), zap.Error(terr))
		}
		manual = slices.DeleteFunc(manual, func(env uuid.UUID) bool { return !slices.Contains(targets, env) })
	}
	if len(failed) > 0 || len(manual) > 0 {
		return got, &PlanSyncError{Releasing: releasing, Failed: failed, Manual: manual}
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
	if sub.Origin == model.SubscriptionFromPortal {
		if err := s.checkPortalPlan(ctx, sub); err != nil {
			return nil, err
		}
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
		if sub.Origin == model.SubscriptionFromPortal {
			cred, err := s.subRepo.PortalCredential(ctx, id)
			if err != nil {
				return nil, err
			}
			if cred == nil || !cred.Dirty {
				return nil, fmt.Errorf("subscription must be active or suspended to revoke (current: %s)", sub.Status)
			}
			break
		}
		granted, err := s.subRepo.GrantedEnvironments(ctx, id)
		if err != nil {
			return nil, err
		}
		unsettled, err := s.subRepo.HasUnsettled(ctx, sub.ConsumerUsername)
		if err != nil {
			return nil, err
		}
		if len(granted) == 0 && !unsettled {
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
	if sub.Origin == model.SubscriptionFromPortal {
		if err := s.checkPortalPlan(ctx, sub); err != nil {
			return nil, err
		}
	}
	if err := s.subRepo.SetReactivated(ctx, id); err != nil {
		return nil, transitionError(err, "suspended")
	}
	return s.synced(ctx, sub, false)
}

// RetryReleases settles the consumers' groups left pending: a release or a
// write that failed, or whose outcome is unknown; and the portal
// subscriptions' consumers left to reconcile.
func (s *SubscriptionService) RetryReleases(ctx context.Context) error {
	pending, err := s.subRepo.PendingGrants(ctx)
	if err != nil {
		return err
	}
	for _, p := range pending {
		_ = s.reconcile(ctx, p.Consumer, p.Environment) // failures stay marked
	}
	due, err := s.subRepo.DuePortalCredentials(ctx)
	if err != nil {
		return err
	}
	s.retryCredentials(ctx, due) // failures stay marked
	return nil
}

// ProvisionAPI settles, now, the groups of the consumers subscribed to api
// that a change of its deployments marked: the plan given in an environment
// it was deployed to, taken away from one it left. What fails stays marked,
// to the retry worker.
func (s *SubscriptionService) ProvisionAPI(ctx context.Context, api uuid.UUID) error {
	pending, err := s.subRepo.PendingGrantsForAPI(ctx, api)
	if err != nil {
		return err
	}
	var failed int
	for _, p := range pending {
		if err := s.reconcile(ctx, p.Consumer, p.Environment); err != nil && !errors.Is(err, errManualGroup) {
			failed++
		}
	}
	due, err := s.subRepo.DuePortalCredentialsForAPI(ctx, api)
	if err != nil {
		return err
	}
	failed += s.retryCredentials(ctx, due)
	if failed > 0 {
		return fmt.Errorf("%d of the API's subscribers' groups left to retry", failed)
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
// plan: those the API is deployed to, the default one while it is deployed
// nowhere.
func (s *SubscriptionService) targets(ctx context.Context, apiDefID uuid.UUID) ([]uuid.UUID, error) {
	deployments, err := s.deployments.ListByAPI(ctx, apiDefID)
	if err != nil {
		return nil, err
	}
	var envs []uuid.UUID
	for _, d := range deployments {
		envs = append(envs, d.EnvironmentID)
	}
	if len(envs) > 0 {
		return envs, nil
	}
	def, err := s.envs.GetDefault(ctx)
	if err != nil || def == nil {
		return nil, fmt.Errorf("no default environment: %v", err)
	}
	return []uuid.UUID{def.ID}, nil
}

// reconcileFor reconciles sub's consumer wherever its group has a state:
// where a change marked it (the transition's environments among them),
// where a group is managed, where a write is in doubt. The environments it
// could not are left marked, to the worker.
func (s *SubscriptionService) reconcileFor(ctx context.Context, sub *model.Subscription) (failed, manual []uuid.UUID) {
	if sub.PlanID == "" {
		return nil, nil
	}
	envs, err := s.subRepo.GrantEnvironments(ctx, sub.ConsumerUsername)
	if err != nil {
		s.logger.Warn("failed to read the consumer's groups", zap.String("subscription", sub.ID.String()), zap.Error(err))
		return []uuid.UUID{uuid.Nil}, nil
	}
	for _, env := range envs {
		switch err := s.reconcile(ctx, sub.ConsumerUsername, env); {
		case errors.Is(err, errManualGroup):
			manual = append(manual, env)
		case err != nil:
			failed = append(failed, env)
		}
	}
	return failed, manual
}

// errManualGroup: the consumer has a group set by hand where its plan is
// to be given; it is left as it is.
var errManualGroup = errors.New("the consumer has another group, set by hand: left as it is")

// definitive tells a write the gateway refused, so did not make, from one
// whose outcome is unknown (an answer lost, a timeout).
func definitive(err error) bool {
	if errors.Is(err, errGroupChanged) {
		return true
	}
	var ge *GatewayError
	if errors.As(err, &ge) {
		return ge.Status >= 400 && ge.Status < 500 && ge.Status != http.StatusRequestTimeout && ge.Status != http.StatusTooManyRequests
	}
	var refused *adminError
	return errors.As(err, &refused) && refused.status >= 400 && refused.status < 500
}

// reconcile brings the consumer's group in env to what its subscriptions
// want now, one caller at a time across replicas. Left marked to reconcile
// when it fails; cleared only if nothing marked it meanwhile.
func (s *SubscriptionService) reconcile(ctx context.Context, consumer string, env uuid.UUID) error {
	log := s.logger.With(zap.String("environment", env.String()), zap.String("consumer", consumer))
	unlock, err := s.subRepo.LockGrants(ctx, consumer, env)
	if err != nil {
		log.Warn("failed to lock the consumer's group", zap.Error(err))
		return err
	}
	defer unlock()
	grant, err := s.subRepo.Grant(ctx, env, consumer)
	if err != nil {
		return err
	}
	version := int64(0)
	if grant != nil {
		version = grant.Version
	}
	for range 3 {
		err = s.reconcileOnce(ctx, consumer, env)
		if !errors.Is(err, errGroupChanged) {
			break
		}
	}
	switch {
	case err == nil, errors.Is(err, errManualGroup):
		// settled: what is left is the operator's
		if rerr := s.subRepo.Reconciled(ctx, env, consumer, version); rerr != nil {
			return rerr
		}
	default:
		if merr := s.subRepo.MarkDirty(ctx, env, consumer); merr != nil {
			log.Warn("failed to mark the consumer's group to reconcile", zap.Error(merr))
		}
	}
	if errors.Is(err, errManualGroup) {
		log.Info("the consumer's group was set by hand: its plan is not given here")
		return err // settled: told, not retried
	}
	if err != nil {
		log.Warn("failed to reconcile the consumer's group", zap.String("reason", adminBackupError(err)))
	}
	return err
}

// reconcileOnce: the plan of the consumer's active subscription there is
// given where its group is the managed one or none; a managed group no
// longer wanted is taken away; a group set by hand is left alone, never
// taken for one the service set.
func (s *SubscriptionService) reconcileOnce(ctx context.Context, consumer string, env uuid.UUID) error {
	desired, err := s.subRepo.DesiredPlan(ctx, consumer, env)
	if err != nil {
		return err
	}
	grant, err := s.subRepo.Grant(ctx, env, consumer)
	if err != nil {
		return err
	}
	if grant == nil {
		grant = &repository.PlanGrant{}
	}
	if desired == "" && grant.Confirmed == "" && !grant.HasIntent {
		return nil // nothing wanted, nothing managed
	}
	client, err := s.clients.GetClient(ctx, env)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	if err != nil {
		return err
	}
	current, found, err := readGroup(ctx, client, consumer)
	if err != nil {
		return err
	}
	confirmed := grant.Confirmed
	if grant.HasIntent && found && current == grant.Intent {
		confirmed = grant.Intent // the write in doubt was made
	}
	if found && current != confirmed {
		confirmed = "" // changed by hand since: no longer the service's
	}
	if !found {
		confirmed = ""
	}
	if confirmed != grant.Confirmed || grant.HasIntent {
		if err := s.subRepo.Confirm(ctx, env, consumer, confirmed); err != nil {
			return err
		}
	}
	if !found {
		return nil // no consumer here: nothing to give, nothing to take away
	}
	ours := confirmed != "" // and current == confirmed
	switch {
	case desired != "" && current == desired:
		return nil // managed already, or the operator's: equal is not ours
	case desired != "" && (ours || current == ""):
		err := s.writeGroup(ctx, client, env, consumer, current, desired)
		if err == nil || errors.Is(err, errGroupChanged) || !definitive(err) {
			return err
		}
		// refused: the plan cannot be given. The managed group goes if no
		// active subscription still gives it here; otherwise it stays
		// until the plan can be given
		if ours {
			wanted, werr := s.subRepo.PlanWanted(ctx, consumer, env, current)
			if werr != nil {
				return werr
			}
			if !wanted {
				if rerr := s.writeGroup(ctx, client, env, consumer, current, ""); rerr != nil {
					return rerr
				}
			}
		}
		return err
	case desired != "":
		return errManualGroup
	case ours:
		return s.writeGroup(ctx, client, env, consumer, current, "")
	}
	return nil
}

// writeGroup sets the consumer's group from expect to group ("" removes).
// The write in doubt is recorded right before it is sent, after every read
// and comparison: confirmed after, dropped when it was not made (refused,
// or the group changed meanwhile), kept when its outcome is unknown.
func (s *SubscriptionService) writeGroup(ctx context.Context, client *APISIXClient, env uuid.UUID, consumer, expect, group string) error {
	sent := false
	err := writeGroup(ctx, client, consumer, expect, group, func() error {
		sent = true
		return s.subRepo.SetIntent(ctx, env, consumer, group)
	})
	switch {
	case err == nil:
		return s.subRepo.Confirm(ctx, env, consumer, group)
	case sent && definitive(err):
		if cerr := s.subRepo.ClearIntent(ctx, env, consumer); cerr != nil {
			return cerr
		}
	}
	return err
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
// is still expect, calling beforeWrite right before the write is sent: errGroupChanged when it is not, the consumer gone
// included. On fuseone-gw this is one store transaction. APISIX's Admin API
// has no conditional write for consumers: the consumer is read again and
// written back, an edit made in between by hand being overwritten.
func writeGroup(ctx context.Context, client *APISIXClient, username, expect, group string, beforeWrite func() error) error {
	if client.store != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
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
	if err := beforeWrite(); err != nil {
		return err
	}
	_, err = client.Update(ctx, "consumers", username, body)
	return err
}
