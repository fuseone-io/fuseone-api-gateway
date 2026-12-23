// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

type SecretRepository struct {
	pool *pgxpool.Pool
}

func NewSecretRepository(pool *pgxpool.Pool) *SecretRepository {
	return &SecretRepository{pool: pool}
}

// --- Local Secrets ---

func (r *SecretRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Secret, []byte, error) {
	var s model.Secret
	var tagsJSON []byte
	var encryptedValue []byte
	err := r.pool.QueryRow(ctx,
		`SELECT id, name, description, encrypted_value, tags, created_by, created_at, updated_at
		 FROM secrets WHERE id = $1`, id,
	).Scan(&s.ID, &s.Name, &s.Description, &encryptedValue, &tagsJSON, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("getting secret by id: %w", err)
	}
	json.Unmarshal(tagsJSON, &s.Tags)
	return &s, encryptedValue, nil
}

func (r *SecretRepository) GetByName(ctx context.Context, name string) (*model.Secret, []byte, error) {
	var s model.Secret
	var tagsJSON []byte
	var encryptedValue []byte
	err := r.pool.QueryRow(ctx,
		`SELECT id, name, description, encrypted_value, tags, created_by, created_at, updated_at
		 FROM secrets WHERE name = $1`, name,
	).Scan(&s.ID, &s.Name, &s.Description, &encryptedValue, &tagsJSON, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("getting secret by name: %w", err)
	}
	json.Unmarshal(tagsJSON, &s.Tags)
	return &s, encryptedValue, nil
}

func (r *SecretRepository) List(ctx context.Context, page, pageSize int) ([]model.Secret, int, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	var total int
	err := r.pool.QueryRow(ctx, "SELECT COUNT(*) FROM secrets").Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting secrets: %w", err)
	}

	rows, err := r.pool.Query(ctx,
		`SELECT id, name, description, tags, created_by, created_at, updated_at
		 FROM secrets ORDER BY created_at DESC LIMIT $1 OFFSET $2`, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing secrets: %w", err)
	}
	defer rows.Close()

	var secrets []model.Secret
	for rows.Next() {
		var s model.Secret
		var tagsJSON []byte
		if err := rows.Scan(&s.ID, &s.Name, &s.Description, &tagsJSON, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scanning secret: %w", err)
		}
		json.Unmarshal(tagsJSON, &s.Tags)
		secrets = append(secrets, s)
	}

	return secrets, total, nil
}

func (r *SecretRepository) Create(ctx context.Context, s *model.Secret, encryptedValue []byte) error {
	tagsJSON, _ := json.Marshal(s.Tags)
	return r.pool.QueryRow(ctx,
		`INSERT INTO secrets (name, description, encrypted_value, tags, created_by)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id, created_at, updated_at`,
		s.Name, s.Description, encryptedValue, tagsJSON, s.CreatedBy,
	).Scan(&s.ID, &s.CreatedAt, &s.UpdatedAt)
}

func (r *SecretRepository) Update(ctx context.Context, id uuid.UUID, description *string, encryptedValue []byte, tags *[]string) error {
	if description != nil {
		if _, err := r.pool.Exec(ctx,
			"UPDATE secrets SET description = $2, updated_at = NOW() WHERE id = $1",
			id, *description); err != nil {
			return fmt.Errorf("updating secret description: %w", err)
		}
	}
	if encryptedValue != nil {
		if _, err := r.pool.Exec(ctx,
			"UPDATE secrets SET encrypted_value = $2, updated_at = NOW() WHERE id = $1",
			id, encryptedValue); err != nil {
			return fmt.Errorf("updating secret value: %w", err)
		}
	}
	if tags != nil {
		tagsJSON, _ := json.Marshal(*tags)
		if _, err := r.pool.Exec(ctx,
			"UPDATE secrets SET tags = $2, updated_at = NOW() WHERE id = $1",
			id, tagsJSON); err != nil {
			return fmt.Errorf("updating secret tags: %w", err)
		}
	}
	return nil
}

func (r *SecretRepository) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, "DELETE FROM secrets WHERE id = $1", id)
	return err
}
