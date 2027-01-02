// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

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
	// The source's deployment, read in one statement: its definition and
	// what governs its access (mode, settings and plan revisions).
	snapshot, sourcePlans, err := s.deployRepo.DeploymentState(ctx, req.ApiDefinitionID, req.SourceEnvID)
	if err != nil {
		return nil, fmt.Errorf("getting source deployment: %w", err)
	}
	if snapshot == nil {
		// Not deployed there: the editable definition, and no plans known.
		sourcePlans = nil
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

	// Compute diff against target environment (if it has a deployment),
	// with the changes of what governs access there. What governs access
	// is shown even to a first deployment there: the approver sees each
	// plan it brings. A failed read of the target is not an absent one.
	var diffSummary json.RawMessage
	targetSnapshot, targetPlans, err := s.deployRepo.DeploymentState(ctx, req.ApiDefinitionID, req.TargetEnvID)
	if err != nil {
		return nil, fmt.Errorf("getting target deployment: %w", err)
	}

	// What the promotion would do there: a plan closed serves nowhere,
	// before or after, and is left out. Whether it can run as it is: the
	// publication refuses one that does not fit the target's mode.
	adhered, err := s.deployRepo.Adhered(ctx, req.ApiDefinitionID, req.TargetEnvID)
	if err != nil {
		return nil, fmt.Errorf("reading the target's adhesion: %w", err)
	}
	refusal := promotionRefusal(sourcePlans, adhered)
	plans := diffPlans(targetPlans, targetSnapshot != nil, sourcePlans)
	closed, err := s.closedAmong(ctx, req.ApiDefinitionID, req.TargetEnvID, plans)
	if err != nil {
		return nil, err
	}
	plans = withoutPlans(plans, closed)
	if targetSnapshot != nil {
		diff, err := ComputeDiff(targetSnapshot, snapshot)
		if err != nil {
			s.logger.Warn("failed to compute diff", zap.Error(err))
		} else {
			diffSummary, _ = json.Marshal(promotionDiff{DiffResult: *diff, Plans: plans, PlansRefusal: refusal})
		}
	} else if plans != nil {
		diffSummary, _ = json.Marshal(promotionDiff{TargetAbsent: true, Plans: plans, PlansRefusal: refusal})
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

	if err := s.promoRepo.CreateWithPlans(ctx, promo, sourcePlans); err != nil {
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
	// With the plans it carried when it was requested, not those
	// published since.
	promoted, err := s.promoRepo.SlotPlans(ctx, id, "promoted")
	if err != nil {
		return nil, err
	}
	// A request whose review was a preview (it recorded why it could not
	// run) runs never: the target changed for it to fit, and a new
	// request is reviewed as it is now. The publication refuses it before
	// checking the target for anything else.
	stored, refusal, ok := storedReview(promo.DiffSummary)
	var published *model.PromotionRequest
	err = s.apiDefSvc.deployPromotion(ctx, promo.ApiDefinitionID, promo.TargetEnvID, &executedBy, promo.DefinitionSnapshot,
		promotionPublication{plans: promoted, stale: !ok || refusal != "", after: func(ctx context.Context, tx pgx.Tx, previous *model.ApiDeployment, previousPlans *repository.DeploymentPlans) error {
			// The target's plans as the publication found them must give
			// the plan changes the approver reviewed, but for plans closed
			// since, which stay closed.
			now := diffPlans(previousPlans, previous != nil, promoted)
			closed, err := s.closedAmong(ctx, promo.ApiDefinitionID, promo.TargetEnvID, stored, now)
			if err != nil {
				return err
			}
			if reviewStale(stored, now, closed) {
				return ErrPromotionReviewStale
			}
			marked, err := s.promoRepo.MarkDeployed(ctx, tx, id, previous)
			if err != nil {
				return err
			}
			if !marked {
				return fmt.Errorf("%w: it was executed meanwhile", ErrPromotionNotApproved)
			}
			if err := s.promoRepo.RecordTargetPrevious(ctx, tx, id, previousPlans); err != nil {
				return err
			}
			if err := s.deployRepo.SetPromotion(ctx, tx, promo.ApiDefinitionID, promo.TargetEnvID, &id); err != nil {
				return err
			}
			published, err = s.promoRepo.GetPublished(ctx, tx, id)
			return err
		}})
	if err != nil {
		// Refused as it stands, the request stays approved: one that does
		// not fit the target's mode says what to change first, and one
		// reviewed as a preview is requested again (it never runs).
		if !errors.Is(err, ErrPromotionNotApproved) && !errors.Is(err, ErrPromotionPlans) &&
			!errors.Is(err, ErrPromotionReviewStale) {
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

	// With the plans the target held, as they were kept.
	previousPlans, err := s.promoRepo.SlotPlans(ctx, id, "target_previous")
	if err != nil {
		return nil, err
	}
	var published *model.PromotionRequest
	err = s.apiDefSvc.deployPromotion(ctx, promo.ApiDefinitionID, promo.TargetEnvID, &by, promo.TargetPreviousSnapshot,
		promotionPublication{rollback: true, plans: previousPlans, after: func(ctx context.Context, tx pgx.Tx, previous *model.ApiDeployment, _ *repository.DeploymentPlans) error {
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

// promotionDiff is what the approver reviews: the definition's changes and
// those of what governs access.
type promotionDiff struct {
	model.DiffResult
	// TargetAbsent: the target has no deployment of the API; the
	// definition's changes are then not listed, its plans are.
	TargetAbsent bool      `json:"target_absent,omitempty"`
	Plans        *planDiff `json:"plans,omitempty"`
	// PlansRefusal: why the publication refuses this promotion as the
	// target is now (see promotionRefusal); its plans are then a preview.
	PlansRefusal string `json:"plans_refusal,omitempty"`
}

// ErrPromotionReviewStale refuses a promotion whose target's plans moved
// since it was reviewed: it would change other plans than those the
// approver saw. A new promotion is reviewed instead.
var ErrPromotionReviewStale = errors.New("the target's plans changed since the promotion was reviewed")

// storedReview reads, from a promotion's stored diff, the plan changes
// reviewed and why it could not run when it was requested ("" if it
// could); ok is false when the diff cannot be read.
func storedReview(reviewed json.RawMessage) (plans *planDiff, refusal string, ok bool) {
	var stored struct {
		Plans   *planDiff `json:"plans"`
		Refusal string    `json:"plans_refusal"`
	}
	if len(reviewed) > 0 {
		if err := json.Unmarshal(reviewed, &stored); err != nil {
			return nil, "", false
		}
	}
	return stored.Plans, stored.Refusal, true
}

// closedAmong reads which of the plans the diffs list are closed.
func (s *PromotionService) closedAmong(ctx context.Context, api, env uuid.UUID, diffs ...*planDiff) (map[uuid.UUID]bool, error) {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	for _, d := range diffs {
		if d == nil {
			continue
		}
		for _, c := range d.Revisions {
			if !seen[c.PlanID] {
				seen[c.PlanID] = true
				ids = append(ids, c.PlanID)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return s.deployRepo.ClosedPlans(ctx, api, env, ids...)
}

// reviewStale reports whether the plan changes now differ from those
// reviewed (stored), leaving out on both sides the plans closed (closed):
// one closed after the review stays closed.
func reviewStale(stored, now *planDiff, closed map[uuid.UUID]bool) bool {
	was, is := withoutPlans(stored, closed), withoutPlans(now, closed)
	if was == nil || is == nil {
		return (was == nil) != (is == nil)
	}
	a, errA := json.Marshal(was)
	b, errB := json.Marshal(is)
	if errA != nil || errB != nil {
		return true
	}
	return !samePlanSettings(a, b)
}

// withoutPlans is d without the revision changes of the plans in leave.
func withoutPlans(d *planDiff, leave map[uuid.UUID]bool) *planDiff {
	if d == nil || len(leave) == 0 {
		return d
	}
	kept := *d
	kept.Revisions = make([]planRevisionChange, 0, len(d.Revisions))
	for _, c := range d.Revisions {
		if !leave[c.PlanID] {
			kept.Revisions = append(kept.Revisions, c)
		}
	}
	return &kept
}

// planDiff compares what governs access in the target and in what is
// promoted. A mode is legacy, plans, none (not deployed) or unknown (not
// recorded).
type planDiff struct {
	Mode struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"mode"`
	Settings *struct {
		From json.RawMessage `json:"from"`
		To   json.RawMessage `json:"to"`
	} `json:"settings,omitempty"`
	Revisions []planRevisionChange `json:"revisions"`
}

type planRevisionChange struct {
	PlanID uuid.UUID `json:"plan_id"`
	From   *int      `json:"from"`
	To     *int      `json:"to"`
}

// diffPlans compares the target's plans with those promoted; deployed
// tells a target without a deployment (mode none) from one whose
// deployment recorded no mode (unknown).
func diffPlans(target *repository.DeploymentPlans, deployed bool, promoted *repository.DeploymentPlans) *planDiff {
	if !target.Plans() && !promoted.Plans() {
		return nil
	}
	mode := func(d *repository.DeploymentPlans) string {
		if d == nil {
			return "unknown"
		}
		return d.Mode
	}
	d := &planDiff{Revisions: []planRevisionChange{}}
	d.Mode.From, d.Mode.To = mode(target), mode(promoted)
	if !deployed {
		d.Mode.From = "none"
	}
	from, to := map[uuid.UUID]int{}, map[uuid.UUID]int{}
	var fromSettings, toSettings json.RawMessage
	if target != nil {
		fromSettings = target.Settings
		for _, p := range target.Pairs {
			from[p.Plan] = p.Revision
		}
	}
	if promoted != nil {
		toSettings = promoted.Settings
		for _, p := range promoted.Pairs {
			to[p.Plan] = p.Revision
		}
	}
	if !samePlanSettings(fromSettings, toSettings) {
		d.Settings = &struct {
			From json.RawMessage `json:"from"`
			To   json.RawMessage `json:"to"`
		}{fromSettings, toSettings}
	}
	ids := map[uuid.UUID]bool{}
	for id := range from {
		ids[id] = true
	}
	for id := range to {
		ids[id] = true
	}
	sorted := make([]uuid.UUID, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	slices.SortFunc(sorted, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	for _, id := range sorted {
		f, inFrom := from[id]
		t, inTo := to[id]
		if inFrom && inTo && f == t {
			continue
		}
		c := planRevisionChange{PlanID: id}
		if inFrom {
			c.From = &f
		}
		if inTo {
			c.To = &t
		}
		d.Revisions = append(d.Revisions, c)
	}
	return d
}

// samePlanSettings compares two JSON documents by value; an absent one equals
// only another absent one.
func samePlanSettings(a, b json.RawMessage) bool {
	var x, y any
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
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
