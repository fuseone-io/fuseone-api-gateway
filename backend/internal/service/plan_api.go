// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// What the admin API does with plans and applications, on top of the
// operations it shares with the rest of the product.

// AccessEnded is how much access a change ended: open subscriptions
// closed and keys revoked, as the database's own cascades did it.
type AccessEnded struct {
	ClosedSubscriptions int `json:"closed_subscriptions"`
	RevokedKeys         int `json:"revoked_keys"`
}

// ending runs change and counts the access of owner it ended.
func (s *PlanService) ending(ctx context.Context, tx pgx.Tx, of repository.AccessOwner, id uuid.UUID,
	change func() error) (AccessEnded, error) {
	subs, keys, err := s.repo.OpenAccess(ctx, tx, of, id)
	if err != nil {
		return AccessEnded{}, err
	}
	if err := change(); err != nil {
		return AccessEnded{}, err
	}
	subsAfter, keysAfter, err := s.repo.OpenAccess(ctx, tx, of, id)
	if err != nil {
		return AccessEnded{}, err
	}
	return AccessEnded{ClosedSubscriptions: subs - subsAfter, RevokedKeys: keys - keysAfter}, nil
}

// ---- applications

func (s *PlanService) ListApplications(ctx context.Context) ([]model.Application, error) {
	return s.repo.ListApplications(ctx)
}

// UpsertApplication creates the application a slug names, owned by
// actor, or makes the one there match name and description. changed is
// whether anything was written. ifMatch, when given, must be its version.
func (s *PlanService) UpsertApplication(ctx context.Context, actor uuid.UUID, slug, name, description string,
	ifMatch *int64) (a *model.Application, created, changed bool, err error) {
	if err := validSlug(slug); err != nil {
		return nil, false, false, err
	}
	if err := validName("name", name); err != nil {
		return nil, false, false, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		var id uuid.UUID
		err = s.repo.Tx(ctx, func(tx pgx.Tx) error {
			cur, err := s.repo.GetApplicationBySlug(ctx, tx, slug, "FOR UPDATE OF a")
			if errors.Is(err, repository.ErrPlanNotFound) {
				if ifMatch != nil {
					return repository.ErrPlanVersion
				}
				id, err = s.repo.InsertApplication(ctx, tx, slug, name, description, actor, actor)
				created, changed = err == nil, err == nil
				return err
			}
			if err != nil {
				return err
			}
			id = cur.ID
			if ifMatch != nil && *ifMatch != cur.Version {
				return repository.ErrPlanVersion
			}
			if cur.Name == name && cur.Description == description {
				return nil
			}
			if cur.Status != "active" {
				return &repository.PlanStateError{Constraint: "applications_status_transition",
					Message: "an archived application is not changed"}
			}
			changed = true
			return s.repo.UpdateApplication(ctx, tx, id, cur.Version, name, description)
		})
		// Two clients creating the same slug: the later converges on it.
		var conflict *repository.PlanConflictError
		if errors.As(err, &conflict) && conflict.Constraint == "applications_slug_key" && attempt == 0 {
			continue
		}
		if err != nil {
			return nil, false, false, err
		}
		a, err = s.repo.GetApplication(ctx, s.repo.Pool(), id)
		return a, created, changed, err
	}
	return nil, false, false, err
}

// ArchiveApplicationEnding archives an application, and says how much
// access that ended.
func (s *PlanService) ArchiveApplicationEnding(ctx context.Context, id uuid.UUID, ifMatch int64) (*model.Application, AccessEnded, error) {
	var ended AccessEnded
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		ended, err = s.ending(ctx, tx, repository.AccessOfApplication, id, func() error {
			return s.repo.ArchiveApplication(ctx, tx, id, ifMatch)
		})
		return err
	}); err != nil {
		return nil, AccessEnded{}, err
	}
	a, err := s.repo.GetApplication(ctx, s.repo.Pool(), id)
	return a, ended, err
}

// ---- plans

// PlanPatch is a change of some of a plan's fields: nil leaves one as it is.
type PlanPatch struct {
	Name, Description, Validation *string
	Characteristics               *[]string
	Position                      *int
	Draft                         []byte
}

// patchPlan applies p to the plan, locked, in tx. Returns whether it
// wrote anything.
func (s *PlanService) patchPlan(ctx context.Context, tx pgx.Tx, cur *model.Plan, p PlanPatch) (bool, error) {
	offer := repository.PlanOffer{Name: cur.Name, Description: cur.Description,
		Characteristics: cur.Characteristics, Position: cur.Position, Validation: cur.Validation}
	if p.Name != nil {
		offer.Name = *p.Name
	}
	if p.Description != nil {
		offer.Description = *p.Description
	}
	if p.Validation != nil {
		offer.Validation = *p.Validation
	}
	if p.Characteristics != nil {
		offer.Characteristics = *p.Characteristics
	}
	if offer.Characteristics == nil {
		offer.Characteristics = []string{}
	}
	if p.Position != nil {
		offer.Position = *p.Position
	}
	if err := validOffer(offer); err != nil {
		return false, err
	}
	draft := []byte(nil)
	if p.Draft != nil {
		canonical, _, err := ParsePlanRules(p.Draft)
		if err != nil {
			return false, err
		}
		if !sameJSONValue(canonical, cur.Draft) {
			draft = canonical
		}
	}
	offerChanged := offer.Name != cur.Name || offer.Description != cur.Description ||
		offer.Position != cur.Position || offer.Validation != cur.Validation ||
		!slices.Equal(offer.Characteristics, cur.Characteristics)
	if !offerChanged && draft == nil {
		return false, nil
	}
	if cur.Status == model.PlanClosed {
		return false, &repository.PlanStateError{Constraint: "plans_status_transition", Message: "a closed plan is not edited"}
	}
	version := cur.Version
	if offerChanged {
		if err := s.repo.UpdateOffer(ctx, tx, cur.ID, version, offer); err != nil {
			return false, err
		}
		version++
	}
	if draft != nil {
		if err := s.repo.UpdateDraft(ctx, tx, cur.ID, version, draft); err != nil {
			return false, err
		}
	}
	return true, nil
}

// PatchPlan changes some of a plan's fields at once. changed is whether
// anything was written.
func (s *PlanService) PatchPlan(ctx context.Context, id uuid.UUID, ifMatch int64, p PlanPatch) (*model.Plan, bool, error) {
	changed := false
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		cur, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if cur.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		changed, err = s.patchPlan(ctx, tx, cur, p)
		return err
	}); err != nil {
		return nil, false, err
	}
	plan, err := s.GetPlan(ctx, id)
	return plan, changed, err
}

// freeze makes a revision of the plan's draft, unless the latest one is
// the same. The plan is locked in tx, and its version advances when a
// revision is made.
func (s *PlanService) freeze(ctx context.Context, tx pgx.Tx, actor uuid.UUID, p *model.Plan) (int, bool, error) {
	body, hash, err := ParsePlanRules(p.Draft)
	if err != nil {
		return 0, false, err
	}
	if p.LatestRevision != nil {
		latest, err := s.repo.GetRevision(ctx, tx, p.ID, *p.LatestRevision)
		if err != nil {
			return 0, false, err
		}
		if latest.BodyHash == hash {
			return latest.Revision, false, nil
		}
	}
	rev, err := s.repo.InsertRevision(ctx, tx, p, body, hash, actor)
	return rev, err == nil, err
}

// PublishPlan opens a plan to subscriptions, making a revision of its
// draft first when it differs from the latest one.
func (s *PlanService) PublishPlan(ctx context.Context, actor, id uuid.UUID, ifMatch int64) (*model.Plan, error) {
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		if p.Status == model.PlanPublished {
			return nil
		}
		if p.Status != model.PlanStaging {
			return &repository.PlanStateError{Constraint: "plans_status_transition",
				Message: "only a plan in staging is published"}
		}
		if _, created, err := s.freeze(ctx, tx, actor, p); err != nil {
			return err
		} else if created {
			if p, err = s.repo.GetPlan(ctx, tx, id, "FOR UPDATE"); err != nil {
				return err
			}
		}
		return s.repo.SetPlanStatus(ctx, tx, id, p.Version, model.PlanPublished)
	}); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, id)
}

// ClosePlan closes a plan for good, and says how much access that ended.
func (s *PlanService) ClosePlan(ctx context.Context, id uuid.UUID, ifMatch int64) (*model.Plan, AccessEnded, error) {
	var ended AccessEnded
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		if p.Status == model.PlanClosed {
			return nil
		}
		ended, err = s.ending(ctx, tx, repository.AccessOfPlan, id, func() error {
			return s.repo.SetPlanStatus(ctx, tx, id, ifMatch, model.PlanClosed)
		})
		return err
	}); err != nil {
		return nil, AccessEnded{}, err
	}
	p, err := s.GetPlan(ctx, id)
	return p, ended, err
}

// DeleteStagedPlan deletes a plan never published. A plan once published
// is closed instead.
func (s *PlanService) DeleteStagedPlan(ctx context.Context, id uuid.UUID, ifMatch int64) error {
	return s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		if p.Status != model.PlanStaging {
			return &repository.PlanStateError{Constraint: "plans_status_transition",
				Message: "only a plan in staging is deleted; close it instead"}
		}
		return s.repo.DeletePlan(ctx, tx, id, ifMatch)
	})
}

// PlanUpsert is the whole of a plan as a client wants it, by its slug.
type PlanUpsert struct {
	Slug, Security, Validation string
	Name, Description          string
	Characteristics            []string
	Position                   int
	Draft                      []byte
}

// UpsertPlan creates the plan of api a slug names, in staging, or makes
// the one there match in. On a plan out of staging, a changed draft is
// made a revision. changed is whether anything was written.
func (s *PlanService) UpsertPlan(ctx context.Context, actor, api uuid.UUID, in PlanUpsert,
	ifMatch *int64) (p *model.Plan, created, changed bool, err error) {
	if err := validSlug(in.Slug); err != nil {
		return nil, false, false, err
	}
	if in.Security != model.PlanSecurityKeyless && in.Security != model.PlanSecurityAPIKey {
		return nil, false, false, invalid("security", "keyless or api_key")
	}
	if in.Validation == "" {
		in.Validation = "manual"
	}
	if in.Characteristics == nil {
		in.Characteristics = []string{}
	}
	if len(in.Draft) == 0 {
		in.Draft = []byte(`{}`)
	}
	for attempt := 0; attempt < 2; attempt++ {
		var id uuid.UUID
		err = s.repo.Tx(ctx, func(tx pgx.Tx) error {
			cur, err := s.repo.GetPlanBySlug(ctx, tx, api, in.Slug, "FOR UPDATE")
			if errors.Is(err, repository.ErrPlanNotFound) {
				if ifMatch != nil {
					return repository.ErrPlanVersion
				}
				if err := validOffer(repository.PlanOffer{Name: in.Name, Description: in.Description,
					Characteristics: in.Characteristics, Position: in.Position, Validation: in.Validation}); err != nil {
					return err
				}
				draft, _, err := ParsePlanRules(in.Draft)
				if err != nil {
					return err
				}
				id, err = s.repo.InsertPlan(ctx, tx, repository.PlanInsert{API: api, Slug: in.Slug,
					Security: in.Security, Validation: in.Validation, Name: in.Name, Description: in.Description,
					Characteristics: in.Characteristics, Position: in.Position, Draft: draft, CreatedBy: actor})
				created, changed = err == nil, err == nil
				return err
			}
			if err != nil {
				return err
			}
			id = cur.ID
			if ifMatch != nil && *ifMatch != cur.Version {
				return repository.ErrPlanVersion
			}
			if cur.Security != in.Security {
				return &repository.PlanStateError{Constraint: "plans_security_fixed",
					Message: "the security of a plan never changes"}
			}
			changed, err = s.patchPlan(ctx, tx, cur, PlanPatch{Name: &in.Name, Description: &in.Description,
				Validation: &in.Validation, Characteristics: &in.Characteristics, Position: &in.Position,
				Draft: in.Draft})
			if err != nil || cur.Status == model.PlanStaging || cur.Status == model.PlanClosed {
				return err
			}
			// What automation sends is what the next deployment serves.
			now, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
			if err != nil {
				return err
			}
			_, made, err := s.freeze(ctx, tx, actor, now)
			changed = changed || made
			return err
		})
		var conflict *repository.PlanConflictError
		if errors.As(err, &conflict) && conflict.Constraint == "plans_api_slug_key" && attempt == 0 {
			continue
		}
		if err != nil {
			return nil, false, false, err
		}
		p, err = s.GetPlan(ctx, id)
		return p, created, changed, err
	}
	return nil, false, false, err
}

// PlanBySlug reads the plan of api a slug names.
func (s *PlanService) PlanBySlug(ctx context.Context, api uuid.UUID, slug string) (*model.Plan, error) {
	return s.repo.GetPlanBySlug(ctx, s.repo.Pool(), api, slug, "")
}

// ---- subscriptions

func (s *PlanService) ListSubscriptions(ctx context.Context, f repository.SubscriptionFilter) ([]model.PlanSubscription, error) {
	return s.repo.ListSubscriptions(ctx, f)
}

// GetKey reads what can be read of a key: no verifier.
func (s *PlanService) GetKey(ctx context.Context, id uuid.UUID) (*model.PlanKey, error) {
	return s.repo.GetKey(ctx, s.repo.Pool(), id)
}
