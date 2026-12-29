// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// KafkaConnectionQuerier defines the interface for stream connection database operations.
type KafkaConnectionQuerier interface {
	Create(ctx context.Context, conn *model.KafkaConnection) error
	Get(ctx context.Context, id uuid.UUID) (*model.KafkaConnection, error)
	Update(ctx context.Context, conn *model.KafkaConnection) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context) ([]model.KafkaConnection, error)
	ListActive(ctx context.Context) ([]model.KafkaConnection, error)
}

// KafkaConnectionRepository implements KafkaConnectionQuerier using PostgreSQL.
type KafkaConnectionRepository struct {
	pool   *pgxpool.Pool
	sealer *sealing.Sealer
}

// NewKafkaConnectionRepository creates a new KafkaConnectionRepository.
func NewKafkaConnectionRepository(pool *pgxpool.Pool) *KafkaConnectionRepository {
	return &KafkaConnectionRepository{pool: pool}
}

const selectCols = `id, name, description,
	COALESCE(connection_type, 'kafka'),
	brokers, security_protocol, sasl_mechanism, sasl_username, sasl_password,
	COALESCE(nats_urls, '{}'), nats_token, nats_nkey_seed, nats_credentials,
	COALESCE(nats_jetstream, false), COALESCE(nats_tls, false), nats_stream,
	tls_ca_cert, tls_client_cert, tls_client_key,
	is_active, created_by, created_at, updated_at`

func scanConn(row interface {
	Scan(dest ...any) error
}) (*model.KafkaConnection, error) {
	conn := &model.KafkaConnection{}
	err := row.Scan(
		&conn.ID, &conn.Name, &conn.Description,
		&conn.ConnectionType,
		&conn.Brokers, &conn.SecurityProtocol,
		&conn.SASLMechanism, &conn.SASLUsername, &conn.SASLPassword,
		&conn.NATSURLs, &conn.NATSToken, &conn.NATSNKeySeed, &conn.NATSCredentials,
		&conn.NATSJetStream, &conn.NATSTLS, &conn.NATSStream,
		&conn.TLSCACert, &conn.TLSClientCert, &conn.TLSClientKey,
		&conn.IsActive, &conn.CreatedBy, &conn.CreatedAt, &conn.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	conn.SetSecretFlags()
	return conn, nil
}

// secrets are the connection's write-only fields, by column.
func secrets(conn *model.KafkaConnection) map[string]**string {
	return map[string]**string{
		"sasl_password": &conn.SASLPassword, "nats_token": &conn.NATSToken,
		"nats_nkey_seed": &conn.NATSNKeySeed, "nats_credentials": &conn.NATSCredentials,
		"tls_client_key": &conn.TLSClientKey,
	}
}

// sealed is a copy of conn to write, with its secrets sealed.
func (r *KafkaConnectionRepository) sealed(conn *model.KafkaConnection) (*model.KafkaConnection, error) {
	conn.SetSecretFlags()
	out := *conn
	for col, f := range secrets(&out) {
		v, err := sealPtr(r.sealer, *f)
		if err != nil {
			return nil, fmt.Errorf("sealing %s: %w", col, err)
		}
		*f = v
	}
	return &out, nil
}

// open opens the sealed secrets of a connection read for connecting.
func (r *KafkaConnectionRepository) open(conn *model.KafkaConnection) error {
	for col, f := range secrets(conn) {
		if err := openPtr(r.sealer, "connection "+conn.ID.String()+": "+col, *f); err != nil {
			return err
		}
	}
	return nil
}

func (r *KafkaConnectionRepository) Create(ctx context.Context, conn *model.KafkaConnection) error {
	query := `INSERT INTO kafka_connections
		(name, description, connection_type,
		 brokers, security_protocol, sasl_mechanism, sasl_username, sasl_password,
		 nats_urls, nats_token, nats_nkey_seed, nats_credentials, nats_jetstream, nats_tls, nats_stream,
		 tls_ca_cert, tls_client_cert, tls_client_key,
		 is_active, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
		RETURNING id, created_at, updated_at`
	s, err := r.sealed(conn)
	if err != nil {
		return err
	}
	return r.pool.QueryRow(ctx, query,
		s.Name, s.Description, s.ConnectionType,
		s.Brokers, s.SecurityProtocol,
		s.SASLMechanism, s.SASLUsername, s.SASLPassword,
		s.NATSURLs, s.NATSToken, s.NATSNKeySeed, s.NATSCredentials,
		s.NATSJetStream, s.NATSTLS, s.NATSStream,
		s.TLSCACert, s.TLSClientCert, s.TLSClientKey,
		s.IsActive, s.CreatedBy,
	).Scan(&conn.ID, &conn.CreatedAt, &conn.UpdatedAt)
}

func (r *KafkaConnectionRepository) Get(ctx context.Context, id uuid.UUID) (*model.KafkaConnection, error) {
	query := `SELECT ` + selectCols + ` FROM kafka_connections WHERE id = $1`
	conn, err := scanConn(r.pool.QueryRow(ctx, query, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if err := r.open(conn); err != nil {
		return nil, err
	}
	return conn, nil
}

func (r *KafkaConnectionRepository) Update(ctx context.Context, conn *model.KafkaConnection) error {
	query := `UPDATE kafka_connections SET
		name=$1, description=$2, connection_type=$3,
		brokers=$4, security_protocol=$5, sasl_mechanism=$6, sasl_username=$7, sasl_password=$8,
		nats_urls=$9, nats_token=$10, nats_nkey_seed=$11, nats_credentials=$12,
		nats_jetstream=$13, nats_tls=$14, nats_stream=$15,
		tls_ca_cert=$16, tls_client_cert=$17, tls_client_key=$18,
		is_active=$19, updated_at=NOW()
		WHERE id=$20`
	s, err := r.sealed(conn)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, query,
		s.Name, s.Description, s.ConnectionType,
		s.Brokers, s.SecurityProtocol,
		s.SASLMechanism, s.SASLUsername, s.SASLPassword,
		s.NATSURLs, s.NATSToken, s.NATSNKeySeed, s.NATSCredentials,
		s.NATSJetStream, s.NATSTLS, s.NATSStream,
		s.TLSCACert, s.TLSClientCert, s.TLSClientKey,
		s.IsActive, s.ID,
	)
	return err
}

// foreignKeyViolation is PostgreSQL's foreign_key_violation.
const foreignKeyViolation = "23503"

// ConnectionInUseError refuses the deletion of a connection Event APIs use.
type ConnectionInUseError struct {
	EventApis []string
}

func (e *ConnectionInUseError) Error() string {
	return "the connection is used by Event APIs: " + strings.Join(e.EventApis, ", ") + "; delete them or move them to another connection first"
}

// Delete deletes the connection; a *ConnectionInUseError while Event APIs
// use it.
func (r *KafkaConnectionRepository) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM kafka_connections WHERE id = $1`, id)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != foreignKeyViolation {
		return err
	}
	names, nerr := NewEventApiRepository(r.pool).NamesUsingConnection(ctx, id)
	if nerr != nil || len(names) == 0 {
		return err
	}
	return &ConnectionInUseError{EventApis: names}
}

func (r *KafkaConnectionRepository) List(ctx context.Context) ([]model.KafkaConnection, error) {
	query := `SELECT ` + selectCols + ` FROM kafka_connections ORDER BY created_at DESC`
	return r.scanConnections(ctx, query)
}

func (r *KafkaConnectionRepository) ListActive(ctx context.Context) ([]model.KafkaConnection, error) {
	query := `SELECT ` + selectCols + ` FROM kafka_connections WHERE is_active = true ORDER BY created_at DESC`
	conns, err := r.scanConnections(ctx, query)
	if err != nil {
		return nil, err
	}
	for i := range conns {
		if err := r.open(&conns[i]); err != nil {
			return nil, err
		}
	}
	return conns, nil
}

func (r *KafkaConnectionRepository) scanConnections(ctx context.Context, query string, args ...any) ([]model.KafkaConnection, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var connections []model.KafkaConnection
	for rows.Next() {
		conn, err := scanConn(rows)
		if err != nil {
			return nil, err
		}
		connections = append(connections, *conn)
	}
	return connections, nil
}
