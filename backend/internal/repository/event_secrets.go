// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/sealing"
)

// The secrets of the Event Gateway's tables: connection credentials and
// webhook signing secrets. They are sealed with GATEWAY_CONFIG_KEY when it
// is set; the Event Gateway opens them with the same key.
var eventSecretColumns = map[string][]string{
	"kafka_connections":     {"sasl_password", "nats_token", "nats_nkey_seed", "nats_credentials", "tls_client_key"},
	"webhook_subscriptions": {"secret"},
}

// SetSealer seals the credentials written from now on, and opens the
// sealed ones Get and ListActive read for connecting (List leaves them).
func (r *KafkaConnectionRepository) SetSealer(s *sealing.Sealer) { r.sealer = s }

// SetSealer seals the signing secrets written from now on. The backend
// never opens them: only the Event Gateway signs.
func (r *WebhookRepository) SetSealer(s *sealing.Sealer) { r.sealer = s }

// sealValue seals a value to write. Empty and already sealed values, the
// latter read back unopened, are kept; without a sealer nothing changes.
func sealValue(s *sealing.Sealer, v string) (string, error) {
	if s == nil || v == "" || sealing.IsSealed(v) {
		return v, nil
	}
	return s.Seal(v)
}

func sealPtr(s *sealing.Sealer, v *string) (*string, error) {
	if v == nil {
		return nil, nil
	}
	out, err := sealValue(s, *v)
	return &out, err
}

// openPtr opens a sealed value read for connecting.
func openPtr(s *sealing.Sealer, field string, v *string) error {
	if v == nil || !sealing.IsSealed(*v) {
		return nil
	}
	if s == nil {
		return fmt.Errorf("%s is sealed and GATEWAY_CONFIG_KEY is not set", field)
	}
	plain, err := s.Open(*v)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	*v = plain
	return nil
}

// SealStoredEventSecrets seals the secrets recorded in clear, and returns
// the rows it sealed. A row changed meanwhile is left for the next start.
func SealStoredEventSecrets(ctx context.Context, pool *pgxpool.Pool, s *sealing.Sealer) (int, error) {
	if s == nil {
		return 0, errors.New("no sealer")
	}
	sealed := 0
	for _, table := range []string{"kafka_connections", "webhook_subscriptions"} {
		n, err := sealTable(ctx, pool, s, table, eventSecretColumns[table])
		sealed += n
		if err != nil {
			return sealed, fmt.Errorf("%s: %w", table, err)
		}
	}
	return sealed, nil
}

func sealTable(ctx context.Context, pool *pgxpool.Pool, s *sealing.Sealer, table string, cols []string) (int, error) {
	clear := make([]string, len(cols))
	for i, c := range cols {
		clear[i] = fmt.Sprintf("(COALESCE(%s, '') <> '' AND left(%s, %d) <> '%s')", c, c, len(sealing.Prefix), sealing.Prefix)
	}
	rows, err := pool.Query(ctx, "SELECT id, "+strings.Join(cols, ", ")+" FROM "+table+
		" WHERE "+strings.Join(clear, " OR "))
	if err != nil {
		return 0, err
	}
	type row struct {
		id   uuid.UUID
		vals []*string
	}
	var todo []row
	for rows.Next() {
		r := row{vals: make([]*string, len(cols))}
		dest := []any{&r.id}
		for i := range r.vals {
			dest = append(dest, &r.vals[i])
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	n := 0
	for _, r := range todo {
		set := make([]string, len(cols))
		same := make([]string, len(cols))
		args := []any{r.id}
		for i, c := range cols {
			v, err := sealPtr(s, r.vals[i])
			if err != nil {
				return n, err
			}
			args = append(args, v, r.vals[i])
			set[i] = fmt.Sprintf("%s = $%d", c, len(args)-1)
			same[i] = fmt.Sprintf("%s IS NOT DISTINCT FROM $%d", c, len(args))
		}
		tag, err := pool.Exec(ctx, "UPDATE "+table+" SET "+strings.Join(set, ", ")+
			" WHERE id = $1 AND "+strings.Join(same, " AND "), args...)
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}
