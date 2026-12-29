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
)

// An Event API's promotion deploys, in the target, the routes the source
// has: the snapshot of the source's deployment, or the Event API as it is
// when it is not deployed there. Review, execution and rollback follow an
// API's promotion.

func (s *PromotionService) createEventApiPromotion(ctx context.Context, req *model.CreatePromotionRequest, requestedBy uuid.UUID) (*model.PromotionRequest, error) {
	if s.events == nil {
		return nil, fmt.Errorf("%w: Event API promotions are not available", ErrInvalidPromotion)
	}
	repo := s.events.repo
	ea, err := repo.GetByID(ctx, *req.EventApiID)
	if err != nil {
		return nil, err
	}
	if ea == nil {
		return nil, ErrEventApiNotFound
	}
	for _, env := range []uuid.UUID{req.SourceEnvID, req.TargetEnvID} {
		if _, err := s.events.environment(ctx, env); err != nil {
			return nil, err
		}
	}
	var snapshot json.RawMessage
	source, err := repo.GetDeployment(ctx, ea.ID, req.SourceEnvID)
	if err != nil {
		return nil, fmt.Errorf("getting the source deployment: %w", err)
	}
	if source != nil {
		snapshot = source.Snapshot
	} else if snapshot, err = json.Marshal(ea.Snapshot()); err != nil {
		return nil, err
	}

	var diffSummary json.RawMessage
	target, err := repo.GetDeployment(ctx, ea.ID, req.TargetEnvID)
	if err != nil {
		s.logger.Warn("failed to get target deployment for diff", zap.Error(err))
	}
	if target != nil {
		if diff, err := ComputeDiff(target.Snapshot, snapshot); err != nil {
			s.logger.Warn("failed to compute diff", zap.Error(err))
		} else {
			diffSummary, _ = json.Marshal(diff)
		}
	}

	promo := &model.PromotionRequest{
		EventApiID:         &ea.ID,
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

// eventTargetMovedOn is why the target, holding current, no longer holds
// promo's deployment, or "".
func eventTargetMovedOn(promo *model.PromotionRequest, current *model.EventApiDeployment) string {
	switch {
	case current == nil:
		return "the Event API is no longer deployed to the target"
	case current.PromotionRequestID == nil || *current.PromotionRequestID != promo.ID:
		return "the target was deployed again since this promotion; only its latest deployment can be rolled back"
	}
	return ""
}

func (s *PromotionService) executeEventApiPromotion(ctx context.Context, promo *model.PromotionRequest, executedBy uuid.UUID) (*model.PromotionRequest, error) {
	if s.events == nil {
		return nil, fmt.Errorf("%w: Event API promotions are not available", ErrInvalidPromotion)
	}
	id, api := promo.ID, *promo.EventApiID
	var published *model.PromotionRequest
	err := s.events.deployPromotion(ctx, api, promo.TargetEnvID, &executedBy, promo.DefinitionSnapshot,
		eventPromotion{after: func(ctx context.Context, tx pgx.Tx, previous *model.EventApiDeployment) error {
			var marked bool
			var err error
			if previous == nil {
				marked, err = s.promoRepo.MarkDeployedOver(ctx, tx, id, false, nil, nil)
			} else {
				marked, err = s.promoRepo.MarkDeployedOver(ctx, tx, id, true, previous.Snapshot, previous.PromotionRequestID)
			}
			if err != nil {
				return err
			}
			if !marked {
				return fmt.Errorf("%w: it was executed meanwhile", ErrPromotionNotApproved)
			}
			if err := s.events.repo.SetDeploymentPromotion(ctx, tx, api, promo.TargetEnvID, &id); err != nil {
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

func (s *PromotionService) rollbackEventApiPromotion(ctx context.Context, promo *model.PromotionRequest, by uuid.UUID) (*model.PromotionRequest, error) {
	if s.events == nil {
		return nil, fmt.Errorf("%w: Event API promotions are not available", ErrInvalidPromotion)
	}
	id, api := promo.ID, *promo.EventApiID
	// Refused before anything is deployed, and again in the rollback's
	// transaction.
	current, err := s.events.repo.GetDeployment(ctx, api, promo.TargetEnvID)
	if err != nil {
		return nil, err
	}
	if reason := eventTargetMovedOn(promo, current); reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrRollbackUnavailable, reason)
	}
	var published *model.PromotionRequest
	err = s.events.deployPromotion(ctx, api, promo.TargetEnvID, &by, promo.TargetPreviousSnapshot,
		eventPromotion{after: func(ctx context.Context, tx pgx.Tx, previous *model.EventApiDeployment) error {
			if reason := eventTargetMovedOn(promo, previous); reason != "" {
				return fmt.Errorf("%w: %s", ErrRollbackUnavailable, reason)
			}
			marked, err := s.promoRepo.MarkRolledBack(ctx, tx, id, by)
			if err != nil {
				return err
			}
			if !marked {
				return fmt.Errorf("%w: it was rolled back meanwhile", ErrRollbackUnavailable)
			}
			if err := s.events.repo.SetDeploymentPromotion(ctx, tx, api, promo.TargetEnvID, promo.TargetPreviousPromotionID); err != nil {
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
