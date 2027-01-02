// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// The first adhesion in an environment activates plans there.
var (
	// ErrActivationForbidden: the caller may not activate plans in the
	// environment, nor set its offline window.
	ErrActivationForbidden = errors.New("activating plans in the environment needs plan_activation:write")
	// ErrActivationUnconfirmed: the operator did not state that traffic
	// nodes out of the gateways' view were taken out of traffic.
	ErrActivationUnconfirmed = errors.New("activating plans needs the operator's statement that traffic nodes out of view were retired")
	// ErrGatewaysNotReady: a connected gateway serves the environment
	// without enforcing plans. The error is a *GatewaysNotReadyError.
	ErrGatewaysNotReady = errors.New("a connected gateway serves the environment without enforcing plans")
)

// GatewaysNotReadyError lists the gateways that hold an activation.
type GatewaysNotReadyError struct {
	Waiting []repository.AdhesionWait
}

func (e *GatewaysNotReadyError) Error() string {
	return fmt.Sprintf("%s: %d gateways", ErrGatewaysNotReady, len(e.Waiting))
}

func (e *GatewaysNotReadyError) Unwrap() error { return ErrGatewaysNotReady }

// PlansActivation is what the caller of an adhesion brings for the
// environment's first one.
type PlansActivation struct {
	// Allowed: the caller holds plan_activation:write.
	Allowed bool
	// Confirmed: the operator states that traffic nodes out of the
	// gateways' view were taken out of traffic. The view alone cannot
	// prove what serves the environment.
	Confirmed bool
	// OfflineWindow, when set, is accepted with the adhesion, in its
	// publication: a refused adhesion leaves the window as it was.
	OfflineWindow time.Duration
}

// activationKey carries an adhesion's activation into its publication.
type activationKey struct{}

type activation struct {
	PlansActivation
	by        *uuid.UUID
	activated bool
}

// AdhereChecked adheres the API to its plans in env as the API does: the
// environment's first adhesion needs act.Allowed, act.Confirmed and no
// connected gateway serving env without plans, decided in the publication.
// Reports whether this adhesion activated plans in env.
func (s *ApiDefinitionService) AdhereChecked(ctx context.Context, id, env uuid.UUID, by *uuid.UUID, act PlansActivation) (*model.ApiDefinition, bool, error) {
	if w := act.OfflineWindow; w != 0 {
		if w < 5*time.Minute || w > 24*time.Hour || w%time.Second != 0 {
			return nil, false, invalid("offline_window_seconds", "whole seconds, from 5 minutes to 24 hours")
		}
		if !act.Allowed {
			return nil, false, ErrActivationForbidden
		}
		if by == nil || *by == uuid.Nil {
			return nil, false, invalid("actor", "an operator is required")
		}
	}
	a := &activation{PlansActivation: act, by: by}
	def, err := s.Adhere(context.WithValue(ctx, activationKey{}, a), id, env, by)
	if err != nil {
		return nil, false, err
	}
	return def, a.activated, nil
}

// activate runs, in the publication of an adhesion made by AdhereChecked,
// after the adhesion lock: it records the window and, for the
// environment's first adhesion, checks what an activation needs.
func (s *ApiDefinitionService) activate(ctx context.Context, env uuid.UUID, adhering bool) error {
	a, _ := ctx.Value(activationKey{}).(*activation)
	if a == nil {
		return nil
	}
	if a.OfflineWindow != 0 {
		if err := s.deployRepo.AcceptPlansWindow(ctx, env, int(a.OfflineWindow/time.Second), *a.by); err != nil {
			return err
		}
	}
	if !adhering {
		return nil
	}
	// An environment is activated by its first adhesion. Adhesions of
	// two APIs may race there: each then checks as a first one.
	st, err := s.deployRepo.PlansEnvironment(ctx, env)
	if err != nil {
		return err
	}
	if st.AdheredAPIs > 0 {
		return nil
	}
	if !a.Allowed {
		return ErrActivationForbidden
	}
	if !a.Confirmed {
		return ErrActivationUnconfirmed
	}
	if len(st.NotReady) > 0 {
		return &GatewaysNotReadyError{Waiting: st.NotReady}
	}
	a.activated = true
	return nil
}

// AdhesionState is an API's adhesion state in env, with the environment's.
type AdhesionState struct {
	repository.AdhesionStatus
	Environment repository.PlansEnvironmentState `json:"environment"`
	// What keeps the API, once adhered, from being protected as committed
	// there now, such as a route overlapping one of its routes; empty
	// when nothing does.
	Blockers []AdhesionBlocker `json:"blockers"`
}

// AdhesionState reads the API's adhesion state in env.
func (s *ApiDefinitionService) AdhesionState(ctx context.Context, id, env uuid.UUID) (AdhesionState, error) {
	if s.deployRepo == nil || env == uuid.Nil {
		return AdhesionState{}, fmt.Errorf("an adhesion names its environment")
	}
	if def, err := s.repo.GetByID(ctx, id); err != nil {
		return AdhesionState{}, err
	} else if def == nil {
		return AdhesionState{}, ErrApiNotFound
	}
	st, err := s.deployRepo.AdhesionStatus(ctx, id, env)
	if err != nil {
		return AdhesionState{}, err
	}
	e, err := s.deployRepo.PlansEnvironment(ctx, env)
	if err != nil {
		return AdhesionState{}, err
	}
	blockers, err := s.committedBlockers(ctx, id, env)
	if err != nil {
		return AdhesionState{}, err
	}
	return AdhesionState{AdhesionStatus: st, Environment: e, Blockers: blockers}, nil
}

// committedBlockers checks the API as committed in env: in full once it
// adhered; before, the overlaps of its deployment there, which its
// adhesion would be refused for. None without a deployment.
func (s *ApiDefinitionService) committedBlockers(ctx context.Context, id, env uuid.UUID) ([]AdhesionBlocker, error) {
	q := s.deployRepo.Querier()
	d, err := s.deployRepo.GetByAPIAndEnv(ctx, id, env)
	if err != nil || d == nil {
		return []AdhesionBlocker{}, err
	}
	adhered, err := s.deployRepo.Adhered(ctx, id, env)
	if err != nil {
		return nil, err
	}
	v, err := repository.AdhesionViewIn(ctx, q, id, env)
	if err != nil {
		return nil, err
	}
	serviceID := ""
	if d.ServiceID != nil {
		serviceID = *d.ServiceID
	}
	out := []AdhesionBlocker{}
	if adhered {
		return append(out, verifyAdhered(v, serviceID)...), nil
	}
	for _, b := range verifyAdhesion(v, serviceID, false) {
		if b.Code == BlockOverlappingRoute {
			out = append(out, b)
		}
	}
	return out, nil
}
