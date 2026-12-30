// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The configuration a stream gets: with the consumers bound to a service
// (its data plane enforces the binding), or without them.
const (
	FormEnforcing = "enforcing"
	FormLegacy    = "legacy"
)

var (
	// ErrStreamRefused: the data plane is revoked, or not of the
	// environment its stream was opened for.
	ErrStreamRefused = errors.New("data plane stream refused")
	// ErrInstanceGone: the control plane instance is stopped, past its TTL
	// or unknown to the registry.
	ErrInstanceGone = errors.New("control plane instance not live")
	// ErrStreamGone: the stream is closed, past its TTL, of another
	// instance or data plane, or unknown.
	ErrStreamGone = errors.New("data plane stream not open")
)

// The presence a stream or an instance keeps, renewed every 30 s: past
// StreamTTL without one it counts no more. Closed streams and gone
// instances are kept StreamRetention, then removed.
const (
	StreamTTL       = 90 * time.Second
	StreamRetention = 24 * time.Hour
)

// StreamRepository records the control plane instances running and the
// Watch streams each serves, besides each data plane's current stream in
// data_planes.
type StreamRepository struct {
	pool *pgxpool.Pool
	// TTL and Retention as above; Batch: the most rows a sweep step takes.
	TTL, Retention time.Duration
	Batch          int
}

func NewStreamRepository(pool *pgxpool.Pool) *StreamRepository {
	return &StreamRepository{pool: pool, TTL: StreamTTL, Retention: StreamRetention, Batch: 1000}
}

var errNotYet = errors.New("not implemented")

// ControlPlaneInstance is a running control plane process.
type ControlPlaneInstance struct {
	ID                uuid.UUID
	Hostname, Version string
	Capabilities      []string
}

func (r *StreamRepository) RegisterInstance(context.Context, ControlPlaneInstance) error {
	return errNotYet
}

func (r *StreamRepository) Beat(context.Context, uuid.UUID, []uuid.UUID) (bool, []uuid.UUID, error) {
	return false, nil, errNotYet
}

func (r *StreamRepository) StopInstance(context.Context, uuid.UUID) error { return errNotYet }

// StreamOpen is a stream as its instance opens it.
type StreamOpen struct {
	ID, Instance uuid.UUID
	Capabilities []string
	Form         string
}

func (r *StreamRepository) Open(context.Context, uuid.UUID, uuid.UUID, Contact, StreamOpen) error {
	return errNotYet
}

func (r *StreamRepository) Sent(context.Context, uuid.UUID, int64) error { return errNotYet }

func (r *StreamRepository) Close(context.Context, uuid.UUID) error { return errNotYet }

// StreamReport is what a data plane reports it serves on a stream.
type StreamReport struct {
	Stream, DataPlane, Environment, Instance uuid.UUID
	Addr                                     string
	WithID                                   bool
	Applied                                  Applied
}

func (r *StreamRepository) Report(context.Context, StreamReport) (bool, error) {
	return false, errNotYet
}

func (r *StreamRepository) Sweep(context.Context) (int, error) { return 0, errNotYet }

func (r *StreamRepository) Capabilities(context.Context, uuid.UUID) (*CapabilityView, error) {
	return nil, errNotYet
}
