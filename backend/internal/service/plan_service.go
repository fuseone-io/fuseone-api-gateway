// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// PlanService manages plans, applications, plan subscriptions and their
// keys. It changes current access only: what a gateway serves is derived
// later from deployments (rules) and this state (access).
type PlanService struct {
	repo *repository.PlanRepository
	// rand is the source of keys; now, the clock of key lifetimes.
	rand io.Reader
	now  func() time.Time
}

func NewPlanService(repo *repository.PlanRepository) *PlanService {
	return &PlanService{repo: repo, rand: rand.Reader, now: time.Now}
}

var (
	// ErrPlanKeyExists: a key is valid; issuing another is a rotation, asked for as such.
	ErrPlanKeyExists = errors.New("the subscription has a valid key: rotate it instead")
)

const (
	// PlanKeyDefaultGrace is how long a replaced key keeps working, by default.
	PlanKeyDefaultGrace = 2 * time.Hour
	PlanKeyMaxGrace     = 7 * 24 * time.Hour
	// PlanOfflineWindowDefault is the offline window proposed by default.
	PlanOfflineWindowDefault = 15 * time.Minute
	planKeyPrefix            = "fo_pk_"
)

func validName(field, s string) error {
	if strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > 255 {
		return invalid(field, "1 to 255 characters")
	}
	return nil
}

func validSlug(s string) error {
	if !planSlugFormat.MatchString(s) {
		return invalid("slug", "lowercase letters, digits and -, up to 100")
	}
	return nil
}

// ---- applications

// ApplicationInput makes an application owned by a person or a service account.
type ApplicationInput struct {
	Slug, Name, Description string
	Owner                   uuid.UUID
}

func (s *PlanService) CreateApplication(ctx context.Context, actor uuid.UUID, in ApplicationInput) (*model.Application, error) {
	if err := validSlug(in.Slug); err != nil {
		return nil, err
	}
	if err := validName("name", in.Name); err != nil {
		return nil, err
	}
	if in.Owner == uuid.Nil {
		return nil, invalid("owner_id", "required")
	}
	var id uuid.UUID
	err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		id, err = s.repo.InsertApplication(ctx, tx, in.Slug, in.Name, in.Description, in.Owner, actor)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.repo.GetApplication(ctx, s.repo.Pool(), id)
}

func (s *PlanService) GetApplication(ctx context.Context, id uuid.UUID) (*model.Application, error) {
	return s.repo.GetApplication(ctx, s.repo.Pool(), id)
}

func (s *PlanService) UpdateApplication(ctx context.Context, id uuid.UUID, ifMatch int64, name, description string) (*model.Application, error) {
	if err := validName("name", name); err != nil {
		return nil, err
	}
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		return s.repo.UpdateApplication(ctx, tx, id, ifMatch, name, description)
	}); err != nil {
		return nil, err
	}
	return s.repo.GetApplication(ctx, s.repo.Pool(), id)
}

// ArchiveApplication archives it for good: its subscriptions close, its keys end.
func (s *PlanService) ArchiveApplication(ctx context.Context, id uuid.UUID, ifMatch int64) (*model.Application, error) {
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		return s.repo.ArchiveApplication(ctx, tx, id, ifMatch)
	}); err != nil {
		return nil, err
	}
	return s.repo.GetApplication(ctx, s.repo.Pool(), id)
}

// ---- plans

// PlanInput makes a plan, staging.
type PlanInput struct {
	Slug, Security, Validation string
	Name, Description          string
	Characteristics            []string
	Position                   int
	Draft                      []byte
}

func validOffer(o repository.PlanOffer) error {
	if err := validName("name", o.Name); err != nil {
		return err
	}
	if utf8.RuneCountInString(o.Description) > 4000 {
		return invalid("description", "at most 4000 characters")
	}
	if len(o.Characteristics) > 20 {
		return invalid("characteristics", "at most 20")
	}
	for _, c := range o.Characteristics {
		if strings.TrimSpace(c) == "" || utf8.RuneCountInString(c) > 120 {
			return invalid("characteristics", "1 to 120 characters each")
		}
	}
	if o.Validation != "auto" && o.Validation != "manual" {
		return invalid("validation", "auto or manual")
	}
	return nil
}

func (s *PlanService) CreatePlan(ctx context.Context, actor, api uuid.UUID, in PlanInput) (*model.Plan, error) {
	if err := validSlug(in.Slug); err != nil {
		return nil, err
	}
	if in.Security != model.PlanSecurityKeyless && in.Security != model.PlanSecurityAPIKey {
		return nil, invalid("security", "keyless or api_key")
	}
	if in.Validation == "" {
		in.Validation = "manual"
	}
	if in.Characteristics == nil {
		in.Characteristics = []string{}
	}
	if err := validOffer(repository.PlanOffer{Name: in.Name, Description: in.Description,
		Characteristics: in.Characteristics, Position: in.Position, Validation: in.Validation}); err != nil {
		return nil, err
	}
	draft, _, err := ParsePlanRules(in.Draft)
	if err != nil {
		return nil, err
	}
	var id uuid.UUID
	err = s.repo.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		id, err = s.repo.InsertPlan(ctx, tx, repository.PlanInsert{API: api, Slug: in.Slug, Security: in.Security,
			Validation: in.Validation, Name: in.Name, Description: in.Description,
			Characteristics: in.Characteristics, Position: in.Position, Draft: draft, CreatedBy: actor})
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, id)
}

func (s *PlanService) GetPlan(ctx context.Context, id uuid.UUID) (*model.Plan, error) {
	return s.repo.GetPlan(ctx, s.repo.Pool(), id, "")
}

func (s *PlanService) ListPlans(ctx context.Context, api uuid.UUID) ([]model.Plan, error) {
	return s.repo.ListPlans(ctx, api)
}

// GetServedPlan reads a plan with where it is served and at which
// revision, in one consistent read.
func (s *PlanService) GetServedPlan(ctx context.Context, id uuid.UUID) (*model.Plan, error) {
	return s.repo.GetServedPlan(ctx, id)
}

// ListServedPlans reads an API's plans with where each is served.
func (s *PlanService) ListServedPlans(ctx context.Context, api uuid.UUID) ([]model.Plan, error) {
	return s.repo.ListServedPlans(ctx, api)
}

// UpdateOffer changes what the portal shows: no rule, no revision, no access.
func (s *PlanService) UpdateOffer(ctx context.Context, id uuid.UUID, ifMatch int64, o repository.PlanOffer) (*model.Plan, error) {
	if o.Characteristics == nil {
		o.Characteristics = []string{}
	}
	if err := validOffer(o); err != nil {
		return nil, err
	}
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		if p.Status == model.PlanClosed {
			return &repository.PlanStateError{Constraint: "plans_status_transition", Message: "a closed plan is not edited"}
		}
		if p.Name == o.Name && p.Description == o.Description && p.Position == o.Position && p.Validation == o.Validation && slices.Equal(p.Characteristics, o.Characteristics) {
			return nil
		}
		return s.repo.UpdateOffer(ctx, tx, id, ifMatch, o)
	}); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, id)
}

// UpdateDraft changes the rules being edited. Nothing serves a draft.
func (s *PlanService) UpdateDraft(ctx context.Context, id uuid.UUID, ifMatch int64, draft []byte) (*model.Plan, error) {
	canonical, _, err := ParsePlanRules(draft)
	if err != nil {
		return nil, err
	}
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		if p.Status == model.PlanClosed {
			return &repository.PlanStateError{Constraint: "plans_status_transition", Message: "a closed plan is not edited"}
		}
		return s.repo.UpdateDraft(ctx, tx, id, ifMatch, canonical)
	}); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, id)
}

// FreezeRevision makes a revision of the draft; the latest revision when
// the draft is the same (created false: nothing written, no new version).
func (s *PlanService) FreezeRevision(ctx context.Context, actor, id uuid.UUID, ifMatch int64) (*model.PlanRevision, bool, error) {
	var rev int
	created := false
	err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		body, hash, err := ParsePlanRules(p.Draft)
		if err != nil {
			return err
		}
		if p.LatestRevision != nil {
			latest, err := s.repo.GetRevision(ctx, tx, id, *p.LatestRevision)
			if err != nil {
				return err
			}
			if latest.BodyHash == hash {
				rev = latest.Revision
				return nil
			}
		}
		rev, err = s.repo.InsertRevision(ctx, tx, p, body, hash, actor)
		created = err == nil
		return err
	})
	if err != nil {
		return nil, false, err
	}
	r, err := s.repo.GetRevision(ctx, s.repo.Pool(), id, rev)
	return r, created, err
}

// Plan status changes. Closing ends access at once, in every environment.
const (
	PlanActionPublish   = "publish"
	PlanActionDeprecate = "deprecate"
	PlanActionClose     = "close"
)

func (s *PlanService) SetPlanStatus(ctx context.Context, id uuid.UUID, ifMatch int64, action string) (*model.Plan, error) {
	to := map[string]string{PlanActionPublish: model.PlanPublished, PlanActionDeprecate: model.PlanDeprecated,
		PlanActionClose: model.PlanClosed}[action]
	if to == "" {
		return nil, invalid("action", "publish, deprecate or close")
	}
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		p, err := s.repo.GetPlan(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if p.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		if p.Status == to {
			return nil
		}
		return s.repo.SetPlanStatus(ctx, tx, id, ifMatch, to)
	}); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, id)
}

// DeletePlan removes a plan never published, or a closed one.
func (s *PlanService) DeletePlan(ctx context.Context, id uuid.UUID, ifMatch int64) error {
	return s.repo.Tx(ctx, func(tx pgx.Tx) error {
		return s.repo.DeletePlan(ctx, tx, id, ifMatch)
	})
}

// ---- API settings

// PutAPISettings writes an API's settings for plans; ifMatch 0 creates them.
func (s *PlanService) PutAPISettings(ctx context.Context, actor uuid.UUID, in model.APIPlanSettings) (*model.APIPlanSettings, error) {
	if err := ValidKeyHeader(in.KeyHeader); err != nil {
		return nil, err
	}
	if in.UpstreamAuthorization == "" {
		in.UpstreamAuthorization = "reserved"
	}
	if in.UpstreamAuthorization != "reserved" && in.UpstreamAuthorization != "passthrough" {
		return nil, invalid("upstream_authorization", "reserved or passthrough")
	}
	filter, err := ParsePlanFilter(in.Filter)
	if err != nil {
		return nil, err
	}
	in.Filter = filter
	if err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		return s.repo.PutAPISettings(ctx, tx, in, actor)
	}); err != nil {
		return nil, err
	}
	return s.repo.GetAPISettings(ctx, s.repo.Pool(), in.APIDefinitionID)
}

// ---- subscriptions

// SubscriptionRequest asks for an application on a plan, in one
// environment, named: access never follows from another environment.
type SubscriptionRequest struct {
	Plan, Application, Environment uuid.UUID
	StartsAt, EndsAt               *time.Time
	Comment                        string
}

func (s *PlanService) RequestSubscription(ctx context.Context, actor uuid.UUID, in SubscriptionRequest) (*model.PlanSubscription, error) {
	if in.Environment == uuid.Nil {
		return nil, invalid("environment_id", "required: a subscription is for one environment")
	}
	if in.Plan == uuid.Nil || in.Application == uuid.Nil {
		return nil, invalid("plan_id", "plan_id and application_id are required")
	}
	if in.StartsAt != nil && in.EndsAt != nil && !in.EndsAt.After(*in.StartsAt) {
		return nil, invalid("ends_at", "after starts_at")
	}
	if utf8.RuneCountInString(in.Comment) > 2000 {
		return nil, invalid("comment", "at most 2000 characters")
	}
	var id uuid.UUID
	err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		// The environment before the plan, as its removal takes them: a
		// removal in flight is waited for, and then refuses the request.
		if err := s.repo.LockSubscriptionEnvironment(ctx, tx, in.Environment); err != nil {
			return err
		}
		p, err := s.repo.GetPlan(ctx, tx, in.Plan, "FOR SHARE")
		if err != nil {
			return err
		}
		status := model.PlanSubscriptionPending
		if p.Validation == "auto" {
			status = model.PlanSubscriptionAccepted
		}
		id, err = s.repo.InsertSubscription(ctx, tx, repository.SubscriptionInsert{Plan: p, Application: in.Application,
			Env: in.Environment, Status: status, StartsAt: in.StartsAt, EndsAt: in.EndsAt, Comment: in.Comment, By: actor})
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetSubscription(ctx, id)
}

func (s *PlanService) GetSubscription(ctx context.Context, id uuid.UUID) (*model.PlanSubscription, error) {
	return s.repo.GetSubscription(ctx, s.repo.Pool(), id, "")
}

// Subscription decisions.
const (
	SubscriptionApprove = "approve"
	SubscriptionReject  = "reject"
	SubscriptionPause   = "pause"
	SubscriptionResume  = "resume"
	SubscriptionClose   = "close"
)

func (s *PlanService) DecideSubscription(ctx context.Context, actor, id uuid.UUID, ifMatch int64, action string) (*model.PlanSubscription, error) {
	sub, _, err := s.DecideSubscriptionEnding(ctx, actor, id, ifMatch, action)
	return sub, err
}

// DecideSubscriptionEnding decides a subscription, and says how much
// access that ended: the keys a rejection or a close revoked.
func (s *PlanService) DecideSubscriptionEnding(ctx context.Context, actor, id uuid.UUID, ifMatch int64, action string) (*model.PlanSubscription, AccessEnded, error) {
	var ended AccessEnded
	to := map[string]string{SubscriptionApprove: model.PlanSubscriptionAccepted, SubscriptionReject: model.PlanSubscriptionRejected,
		SubscriptionPause: model.PlanSubscriptionPaused, SubscriptionResume: model.PlanSubscriptionAccepted,
		SubscriptionClose: model.PlanSubscriptionClosed}[action]
	if to == "" {
		return nil, ended, invalid("action", "approve, reject, pause, resume or close")
	}
	err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		cur, err := s.repo.GetSubscription(ctx, tx, id, "")
		if err != nil {
			return err
		}
		// The plan before the subscription: the order every writer takes.
		if _, err := s.repo.GetPlan(ctx, tx, cur.PlanID, "FOR SHARE"); err != nil {
			return err
		}
		cur, err = s.repo.GetSubscription(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if cur.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		// approve and resume both go to accepted: from pending, from paused.
		if cur.Status == to ||
			(action == SubscriptionApprove && cur.Status != model.PlanSubscriptionPending) ||
			(action == SubscriptionResume && cur.Status != model.PlanSubscriptionPaused) {
			return &repository.PlanStateError{Constraint: "plan_subscriptions_status_transition",
				Message: "cannot " + action + " a " + cur.Status + " subscription"}
		}
		decided := action == SubscriptionApprove || action == SubscriptionReject
		reason := map[string]string{SubscriptionReject: "rejected_by_operator", SubscriptionClose: "closed_by_operator"}[action]
		ended, err = s.ending(ctx, tx, repository.AccessOfSubscription, id, func() error {
			return s.repo.SetSubscriptionStatus(ctx, tx, id, ifMatch, to, reason, decided, actor)
		})
		return err
	})
	if err != nil {
		return nil, AccessEnded{}, err
	}
	sub, err := s.GetSubscription(ctx, id)
	return sub, ended, err
}

// ---- keys

// IssuedPlanKey is a key as issued: Token is shown this once, never stored.
type IssuedPlanKey struct {
	Token               string
	Key                 *model.PlanKey
	SubscriptionVersion int64
	// Replaced is how many valid keys a rotation put in their grace.
	Replaced int
}

// PlanKeyOptions: Rotate replaces the valid keys, which keep working for
// Grace (default 2 h, at most 7 days, 0 ends them now).
type PlanKeyOptions struct {
	Rotate    bool
	Grace     *time.Duration
	ExpiresAt *time.Time
}

// newPlanKey makes a token and its verifier: the SHA-256 of the whole
// ASCII token. The token has 256 random bits.
func (s *PlanService) newPlanKey() (token, verifier, hint string, err error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(s.rand, b); err != nil {
		return "", "", "", err
	}
	token = planKeyPrefix + base64.RawURLEncoding.EncodeToString(b)
	return token, PlanKeyVerifier(token), token[len(token)-4:], nil
}

// PlanKeyVerifier is what is kept of a key, and what a gateway compares.
func PlanKeyVerifier(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "sha256:v1:" + hex.EncodeToString(sum[:])
}

// IssueKey issues a key to an accepted subscription. ifMatch is the
// subscription's version, which each issuance advances: a repeated request
// gets ErrPlanVersion, never a second key or the token again.
func (s *PlanService) IssueKey(ctx context.Context, actor, sub uuid.UUID, ifMatch int64, o PlanKeyOptions) (*IssuedPlanKey, error) {
	grace := PlanKeyDefaultGrace
	if o.Grace != nil {
		if !o.Rotate {
			return nil, invalid("grace", "only for a rotation")
		}
		grace = *o.Grace
	}
	if grace < 0 || grace > PlanKeyMaxGrace {
		return nil, invalid("grace", "between 0 and 7 days")
	}
	now := s.now()
	if o.ExpiresAt != nil && !o.ExpiresAt.After(now) {
		return nil, invalid("expires_at", "in the future")
	}
	token, verifier, hint, err := s.newPlanKey()
	if err != nil {
		return nil, err
	}
	out := &IssuedPlanKey{Token: token}
	err = s.repo.Tx(ctx, func(tx pgx.Tx) error {
		cur, err := s.repo.GetSubscription(ctx, tx, sub, "FOR UPDATE")
		if err != nil {
			return err
		}
		if cur.Version != ifMatch {
			return repository.ErrPlanVersion
		}
		keys, err := s.repo.ListKeys(ctx, tx, sub)
		if err != nil {
			return err
		}
		valid := false
		out.Replaced = 0
		for _, k := range keys {
			if k.RevokedAt == nil && k.GraceUntil == nil && (k.ExpiresAt == nil || k.ExpiresAt.After(now)) {
				valid = true
				out.Replaced++
			}
		}
		if !o.Rotate {
			out.Replaced = 0
		}
		if valid && !o.Rotate {
			return ErrPlanKeyExists
		}
		id, err := s.repo.InsertKey(ctx, tx, sub, verifier, hint, o.ExpiresAt, actor)
		if err != nil {
			return err
		}
		if o.Rotate {
			if err := s.repo.ReplaceKeys(ctx, tx, sub, id, now.Add(grace)); err != nil {
				return err
			}
		}
		if out.SubscriptionVersion, err = s.repo.TouchSubscription(ctx, tx, sub); err != nil {
			return err
		}
		out.Key, err = s.repo.GetKey(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListKeys reads what can be read of a subscription's keys: no verifier.
func (s *PlanService) ListKeys(ctx context.Context, sub uuid.UUID) ([]model.PlanKey, error) {
	return s.repo.ListKeys(ctx, s.repo.Pool(), sub)
}

// RevokeKey ends a key now, any grace included. Revoking it again changes nothing.
func (s *PlanService) RevokeKey(ctx context.Context, actor, id uuid.UUID, reason string) (*model.PlanKey, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "revoked"
	}
	if utf8.RuneCountInString(reason) > 255 {
		return nil, invalid("reason", "at most 255 characters")
	}
	err := s.repo.Tx(ctx, func(tx pgx.Tx) error {
		k, err := s.repo.GetKey(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := s.repo.GetSubscription(ctx, tx, k.SubscriptionID, "FOR UPDATE"); err != nil {
			return err
		}
		revoked, err := s.repo.RevokeKey(ctx, tx, id, reason, actor)
		if err != nil || !revoked {
			return err
		}
		_, err = s.repo.TouchSubscription(ctx, tx, k.SubscriptionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.repo.GetKey(ctx, s.repo.Pool(), id)
}

// ---- environments

// AcceptOfflineWindow records an operator's acceptance of the window for an
// environment (5 minutes to 24 h). Without it, no API there adheres to plans.
func (s *PlanService) AcceptOfflineWindow(ctx context.Context, actor, env uuid.UUID, window time.Duration) error {
	if actor == uuid.Nil {
		return invalid("actor", "an operator is required")
	}
	// Allow for the 60 s admission margin and a clock up to 60 s ahead,
	// with the first renewal scheduled one third into the window.
	if window < 5*time.Minute || window > 24*time.Hour || window%time.Second != 0 {
		return invalid("offline_window", "whole seconds, from 5 minutes to 24 hours")
	}
	return s.repo.AcceptOfflineWindow(ctx, env, int(window/time.Second), actor)
}
