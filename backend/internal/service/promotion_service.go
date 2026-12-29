// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type PromotionService struct {
	promoRepo  *repository.PromotionRequestRepository
	deployRepo *repository.ApiDeploymentRepository
	apiDefRepo *repository.ApiDefinitionRepository
	apiDefSvc  *ApiDefinitionService
	events     *EventApiDeployer
	logger     *zap.Logger
}

// UseEventApis lets the service promote Event APIs, which events deploys.
func (s *PromotionService) UseEventApis(events *EventApiDeployer) { s.events = events }

func NewPromotionService(
	promoRepo *repository.PromotionRequestRepository,
	deployRepo *repository.ApiDeploymentRepository,
	apiDefRepo *repository.ApiDefinitionRepository,
	apiDefSvc *ApiDefinitionService,
	logger *zap.Logger,
) *PromotionService {
	return &PromotionService{
		promoRepo:  promoRepo,
		deployRepo: deployRepo,
		apiDefRepo: apiDefRepo,
		apiDefSvc:  apiDefSvc,
		logger:     logger,
	}
}

// Create builds a promotion request by snapshotting the source environment's definition
// and computing a diff against the target environment (if deployed there).
func (s *PromotionService) Create(ctx context.Context, req *model.CreatePromotionRequest, requestedBy uuid.UUID) (*model.PromotionRequest, error) {
	switch {
	case (req.ApiDefinitionID == uuid.Nil) == (req.EventApiID == nil):
		return nil, fmt.Errorf("%w: name an API or an Event API", ErrInvalidPromotion)
	case req.SourceEnvID == req.TargetEnvID:
		return nil, fmt.Errorf("%w: the source and the target are the same environment", ErrInvalidPromotion)
	case req.EventApiID != nil:
		return s.createEventApiPromotion(ctx, req, requestedBy)
	}
	// Get the source deployment snapshot
	sourceDeploy, err := s.deployRepo.GetByAPIAndEnv(ctx, req.ApiDefinitionID, req.SourceEnvID)
	if err != nil {
		return nil, fmt.Errorf("getting source deployment: %w", err)
	}

	// Determine the definition snapshot to promote
	var snapshot json.RawMessage
	if sourceDeploy != nil && sourceDeploy.DefinitionSnapshot != nil {
		snapshot = sourceDeploy.DefinitionSnapshot
	} else {
		// Fall back to the current API definition
		apiDef, err := s.apiDefRepo.GetByID(ctx, req.ApiDefinitionID)
		if err != nil {
			return nil, fmt.Errorf("getting api definition: %w", err)
		}
		if apiDef == nil {
			return nil, fmt.Errorf("api definition not found")
		}
		snapshot = apiDef.Definition
	}

	// Compute diff against target environment (if it has a deployment)
	var diffSummary json.RawMessage
	targetDeploy, err := s.deployRepo.GetByAPIAndEnv(ctx, req.ApiDefinitionID, req.TargetEnvID)
	if err != nil {
		s.logger.Warn("failed to get target deployment for diff", zap.Error(err))
	}

	if targetDeploy != nil && targetDeploy.DefinitionSnapshot != nil {
		diff, err := ComputeDiff(targetDeploy.DefinitionSnapshot, snapshot)
		if err != nil {
			s.logger.Warn("failed to compute diff", zap.Error(err))
		} else {
			diffSummary, _ = json.Marshal(diff)
		}
	}

	promo := &model.PromotionRequest{
		ApiDefinitionID:    req.ApiDefinitionID,
		SourceEnvID:        req.SourceEnvID,
		TargetEnvID:        req.TargetEnvID,
		Status:             model.PromotionPending,
		DefinitionSnapshot: snapshot,
		DiffSummary:        diffSummary,
		RequestedBy:        requestedBy,
	}

	if err := s.promoRepo.Create(ctx, promo); err != nil {
		return nil, fmt.Errorf("creating promotion request: %w", err)
	}

	return promo, nil
}

// Review approves or rejects a promotion request.
func (s *PromotionService) Review(ctx context.Context, id uuid.UUID, action string, reviewedBy uuid.UUID, comment string) (*model.PromotionRequest, error) {
	promo, err := s.promoRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if promo == nil {
		return nil, ErrPromotionNotFound
	}
	if promo.Status != model.PromotionPending {
		return nil, fmt.Errorf("promotion request is not pending (current: %s)", promo.Status)
	}

	var newStatus string
	switch action {
	case "approve":
		newStatus = model.PromotionApproved
	case "reject":
		newStatus = model.PromotionRejected
	default:
		return nil, fmt.Errorf("invalid action: %s (must be 'approve' or 'reject')", action)
	}

	if err := s.promoRepo.SetReviewed(ctx, id, newStatus, reviewedBy, comment); err != nil {
		return nil, fmt.Errorf("reviewing promotion: %w", err)
	}

	return s.promoRepo.GetByID(ctx, id)
}

// Execute deploys an approved promotion to the target environment, and
// keeps what the target held before, for a rollback.
func (s *PromotionService) Execute(ctx context.Context, id uuid.UUID, executedBy uuid.UUID) (*model.PromotionRequest, error) {
	promo, err := s.promoRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if promo == nil {
		return nil, ErrPromotionNotFound
	}
	if promo.Status != model.PromotionApproved {
		return nil, fmt.Errorf("%w: it must be approved before execution (current: %s)", ErrPromotionNotApproved, promo.Status)
	}
	if promo.EventApiID != nil {
		return s.executeEventApiPromotion(ctx, promo, executedBy)
	}

	// Deploy what was reviewed: the snapshot, not the definition as it is
	// now (it may have been edited since the approval). The promotion is
	// marked deployed in the deployment's transaction: of executions that
	// race, one deploys it.
	var published *model.PromotionRequest
	err = s.apiDefSvc.deployPromotion(ctx, promo.ApiDefinitionID, promo.TargetEnvID, &executedBy, promo.DefinitionSnapshot,
		promotionPublication{after: func(ctx context.Context, tx pgx.Tx, previous *model.ApiDeployment) error {
			marked, err := s.promoRepo.MarkDeployed(ctx, tx, id, previous)
			if err != nil {
				return err
			}
			if !marked {
				return fmt.Errorf("%w: it was executed meanwhile", ErrPromotionNotApproved)
			}
			if err := s.deployRepo.SetPromotion(ctx, tx, promo.ApiDefinitionID, promo.TargetEnvID, &id); err != nil {
				return err
			}
			published, err = s.promoRepo.GetPublished(ctx, tx, id)
			return err
		}})
	if err != nil {
		if !errors.Is(err, ErrPromotionNotApproved) {
			if setErr := s.promoRepo.SetFailed(ctx, id); setErr != nil {
				s.logger.Warn("failed to mark promotion as failed", zap.Error(setErr))
			}
		}
		return nil, fmt.Errorf("deploying to target environment: %w", err)
	}

	return published, nil
}

// Rollback gives the target of a deployed promotion back the deployment it
// had before: its snapshot is deployed again, as of the promotion it was
// of, and the promotion is marked rolled back. It is refused
// (ErrRollbackUnavailable) when that deployment is not known, when there
// was none, and once the target holds another deployment than the
// promotion's.
func (s *PromotionService) Rollback(ctx context.Context, id uuid.UUID, by uuid.UUID) (*model.PromotionRequest, error) {
	promo, err := s.promoRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if promo == nil {
		return nil, ErrPromotionNotFound
	}
	if reason := rollbackRefusal(promo); reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrRollbackUnavailable, reason)
	}
	if promo.EventApiID != nil {
		return s.rollbackEventApiPromotion(ctx, promo, by)
	}
	// Refused before anything is deployed, and again in the rollback's
	// transaction, which no other deployment to the target interleaves with.
	current, err := s.deployRepo.GetByAPIAndEnv(ctx, promo.ApiDefinitionID, promo.TargetEnvID)
	if err != nil {
		return nil, err
	}
	if reason := targetMovedOn(promo, current); reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrRollbackUnavailable, reason)
	}

	var published *model.PromotionRequest
	err = s.apiDefSvc.deployPromotion(ctx, promo.ApiDefinitionID, promo.TargetEnvID, &by, promo.TargetPreviousSnapshot,
		promotionPublication{rollback: true, after: func(ctx context.Context, tx pgx.Tx, previous *model.ApiDeployment) error {
			if reason := targetMovedOn(promo, previous); reason != "" {
				return fmt.Errorf("%w: %s", ErrRollbackUnavailable, reason)
			}
			marked, err := s.promoRepo.MarkRolledBack(ctx, tx, id, by)
			if err != nil {
				return err
			}
			if !marked {
				return fmt.Errorf("%w: it was rolled back meanwhile", ErrRollbackUnavailable)
			}
			// The target is back to the deployment before the promotion,
			// and the promotion that one was of can be rolled back in turn.
			if err := s.deployRepo.SetPromotion(ctx, tx, promo.ApiDefinitionID, promo.TargetEnvID, promo.TargetPreviousPromotionID); err != nil {
				return err
			}
			published, err = s.promoRepo.GetPublished(ctx, tx, id)
			return err
		}})
	if err != nil {
		return nil, fmt.Errorf("rolling back the promotion: %w", err)
	}
	return published, nil
}

// rollbackRefusal is why promo, as it was read, cannot be rolled back, or "".
func rollbackRefusal(promo *model.PromotionRequest) string {
	switch {
	case promo.Status == model.PromotionRolledBack:
		return "it was already rolled back"
	case promo.Status != model.PromotionDeployed:
		return fmt.Sprintf("only a deployed promotion can be rolled back (current: %s)", promo.Status)
	case promo.TargetPrevious != nil && *promo.TargetPrevious == model.TargetPreviousNone:
		return "the API was not deployed to the target before this promotion; remove its deployment there instead"
	case promo.TargetPrevious == nil || len(promo.TargetPreviousSnapshot) == 0:
		return "what the target had before this promotion was not recorded"
	}
	return ""
}

// targetMovedOn is why the target, holding current, no longer holds
// promo's deployment, or "".
func targetMovedOn(promo *model.PromotionRequest, current *model.ApiDeployment) string {
	switch {
	case current == nil:
		return "the API is no longer deployed to the target"
	case current.PromotionRequestID == nil || *current.PromotionRequestID != promo.ID:
		return "the target was deployed again since this promotion; only its latest deployment can be rolled back"
	}
	return ""
}

// List returns promotion requests with optional filters: an API's, an
// Event API's.
func (s *PromotionService) List(ctx context.Context, status string, apiDefID, eventApiID *uuid.UUID) ([]model.PromotionRequest, error) {
	return s.promoRepo.List(ctx, status, apiDefID, eventApiID)
}

// GetByID returns a single promotion request.
func (s *PromotionService) GetByID(ctx context.Context, id uuid.UUID) (*model.PromotionRequest, error) {
	return s.promoRepo.GetByID(ctx, id)
}

var (
	ErrPromotionNotFound = errors.New("promotion request not found")
	// ErrPromotionNotApproved: an execution of a promotion that is not, or
	// no longer, approved.
	ErrPromotionNotApproved = errors.New("promotion request is not approved")
	// ErrRollbackUnavailable: the target cannot be given back what it had
	// before the promotion; the error says why.
	ErrRollbackUnavailable = errors.New("the promotion cannot be rolled back")
	// ErrInvalidPromotion: a promotion request that names no subject, two,
	// or one environment twice.
	ErrInvalidPromotion = errors.New("invalid promotion request")
)
