// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// KafkaHandler handles Kafka connection CRUD and topic browser proxy endpoints.
type KafkaHandler struct {
	repo        repository.KafkaConnectionQuerier
	logger      *zap.Logger
	auditLogger *middleware.AuditLogger
}

// NewKafkaHandler creates a new KafkaHandler.
func NewKafkaHandler(repo repository.KafkaConnectionQuerier, auditLogger *middleware.AuditLogger, logger *zap.Logger) *KafkaHandler {
	return &KafkaHandler{
		repo:        repo,
		logger:      logger,
		auditLogger: auditLogger,
	}
}

// --- Connection CRUD ---

// ListConnections returns all Kafka connections.
func (h *KafkaHandler) ListConnections(c *gin.Context) {
	connections, err := h.repo.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if connections == nil {
		connections = []model.KafkaConnection{}
	}
	c.JSON(http.StatusOK, gin.H{"data": connections})
}

// GetConnection returns a single Kafka connection by ID.
func (h *KafkaHandler) GetConnection(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid connection ID"}})
		return
	}

	conn, err := h.repo.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if conn == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "connection not found"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": conn})
}

type createKafkaConnectionRequest struct {
	Name           string `json:"name" binding:"required"`
	Description    string `json:"description"`
	ConnectionType string `json:"connection_type"`
	IsActive       *bool  `json:"is_active"`
	// Kafka fields
	Brokers          []string `json:"brokers"`
	SecurityProtocol string   `json:"security_protocol"`
	SASLMechanism    *string  `json:"sasl_mechanism"`
	SASLUsername     *string  `json:"sasl_username"`
	SASLPassword     *string  `json:"sasl_password"`
	// NATS fields
	NATSURLs        []string `json:"nats_urls"`
	NATSToken       *string  `json:"nats_token"`
	NATSNKeySeed    *string  `json:"nats_nkey_seed"`
	NATSCredentials *string  `json:"nats_credentials"`
	NATSJetStream   bool     `json:"nats_jetstream"`
	NATSTLS         bool     `json:"nats_tls"`
	// NATSStream: settings of the JetStream streams the Event Gateway creates
	NATSStream json.RawMessage `json:"nats_stream"`
	// TLS (Kafka SSL / SASL_SSL, NATS), PEM
	TLSCACert     *string `json:"tls_ca_cert"`
	TLSClientCert *string `json:"tls_client_cert"`
	TLSClientKey  *string `json:"tls_client_key"`
}

// CreateConnection creates a new stream connection (Kafka or NATS).
func (h *KafkaHandler) CreateConnection(c *gin.Context) {
	var req createKafkaConnectionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	connType := req.ConnectionType
	if connType == "" {
		connType = "kafka"
	}
	if !model.ValidConnectionTypes[connType] {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid connection_type; must be kafka or nats"}})
		return
	}

	if connType == "kafka" {
		if len(req.Brokers) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "brokers must not be empty for Kafka connections"}})
			return
		}
		securityProtocol := req.SecurityProtocol
		if securityProtocol == "" {
			securityProtocol = "PLAINTEXT"
		}
		if !model.ValidSecurityProtocols[securityProtocol] {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid security_protocol"}})
			return
		}
		if req.SASLMechanism != nil && !model.ValidSASLMechanisms[*req.SASLMechanism] {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid sasl_mechanism"}})
			return
		}
		req.SecurityProtocol = securityProtocol
	} else {
		if len(req.NATSURLs) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "nats_urls must not be empty for NATS connections"}})
			return
		}
	}

	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}

	var createdBy *uuid.UUID
	if uid, exists := c.Get("user_id"); exists {
		if parsed, err := uuid.Parse(uid.(string)); err == nil {
			createdBy = &parsed
		}
	}

	conn := &model.KafkaConnection{
		Name:             req.Name,
		Description:      req.Description,
		ConnectionType:   connType,
		IsActive:         isActive,
		CreatedBy:        createdBy,
		Brokers:          req.Brokers,
		SecurityProtocol: req.SecurityProtocol,
		SASLMechanism:    req.SASLMechanism,
		SASLUsername:     req.SASLUsername,
		SASLPassword:     req.SASLPassword,
		NATSURLs:         req.NATSURLs,
		NATSToken:        req.NATSToken,
		NATSNKeySeed:     req.NATSNKeySeed,
		NATSCredentials:  req.NATSCredentials,
		NATSJetStream:    req.NATSJetStream,
		NATSTLS:          req.NATSTLS,
		TLSCACert:        req.TLSCACert,
		TLSClientCert:    req.TLSClientCert,
		TLSClientKey:     req.TLSClientKey,
	}
	stream, err := parseNATSStream(req.NATSStream)
	if err == nil && stream != nil && !usesJetStream(conn) {
		err = errNATSStreamNeedsJetStream
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	conn.NATSStream = stream
	if err := normalizeConnection(conn); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	if err := h.repo.Create(c.Request.Context(), conn); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	id := conn.ID.String()
	h.auditLogger.LogSuccess(c, "create", "kafka_connection", &id, "")

	c.JSON(http.StatusCreated, gin.H{"data": conn})
}

type updateKafkaConnectionRequest struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	IsActive    *bool   `json:"is_active"`
	// Kafka fields
	Brokers          []string `json:"brokers"`
	SecurityProtocol *string  `json:"security_protocol"`
	SASLMechanism    *string  `json:"sasl_mechanism"`
	SASLUsername     *string  `json:"sasl_username"`
	SASLPassword     *string  `json:"sasl_password"`
	// NATS fields
	NATSURLs        []string `json:"nats_urls"`
	NATSToken       *string  `json:"nats_token"`
	NATSNKeySeed    *string  `json:"nats_nkey_seed"`
	NATSCredentials *string  `json:"nats_credentials"`
	NATSJetStream   *bool    `json:"nats_jetstream"`
	NATSTLS         *bool    `json:"nats_tls"`
	// NATSStream: omitted keeps the settings, null clears them
	NATSStream json.RawMessage `json:"nats_stream"`
	// TLS: omitted keeps the setting, "" clears it
	TLSCACert     *string `json:"tls_ca_cert"`
	TLSClientCert *string `json:"tls_client_cert"`
	TLSClientKey  *string `json:"tls_client_key"`
}

// UpdateConnection updates an existing Kafka connection.
func (h *KafkaHandler) UpdateConnection(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid connection ID"}})
		return
	}

	existing, err := h.repo.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if existing == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "connection not found"}})
		return
	}

	var req updateKafkaConnectionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	if req.Name != nil {
		if *req.Name == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "name must not be empty"}})
			return
		}
		existing.Name = *req.Name
	}
	if req.Description != nil {
		existing.Description = *req.Description
	}
	// Older rows may carry the other provider's unused switch. Drop it
	// before merging the edit so an unrelated change can still be saved.
	if existing.ConnectionType == "kafka" {
		existing.NATSTLS = false
	} else if existing.SecurityProtocol != "PLAINTEXT" {
		existing.SecurityProtocol = ""
	}
	// Kafka fields
	if req.Brokers != nil {
		existing.Brokers = req.Brokers
	}
	if req.SecurityProtocol != nil {
		if !model.ValidSecurityProtocols[*req.SecurityProtocol] {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid security_protocol"}})
			return
		}
		existing.SecurityProtocol = *req.SecurityProtocol
	}
	// Discard inherited credentials before applying the request. An explicit
	// SASL setting on a non-SASL protocol must still reach validation.
	if !usesKafkaSASL(existing) {
		existing.SASLMechanism, existing.SASLUsername, existing.SASLPassword = nil, nil, nil
	}
	if req.SASLMechanism != nil {
		if !model.ValidSASLMechanisms[*req.SASLMechanism] {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid sasl_mechanism"}})
			return
		}
		existing.SASLMechanism = req.SASLMechanism
	}
	if req.SASLUsername != nil {
		existing.SASLUsername = req.SASLUsername
	}
	if req.SASLPassword != nil {
		existing.SASLPassword = req.SASLPassword
	}
	// NATS fields
	if req.NATSURLs != nil {
		existing.NATSURLs = req.NATSURLs
	}
	if req.NATSToken != nil {
		existing.NATSToken = req.NATSToken
	}
	if req.NATSNKeySeed != nil {
		existing.NATSNKeySeed = req.NATSNKeySeed
	}
	if req.NATSCredentials != nil {
		existing.NATSCredentials = req.NATSCredentials
	}
	if req.NATSJetStream != nil {
		existing.NATSJetStream = *req.NATSJetStream
	}
	if req.NATSTLS != nil {
		existing.NATSTLS = *req.NATSTLS
	}
	if req.TLSCACert != nil {
		existing.TLSCACert = req.TLSCACert
	}
	if req.TLSClientCert != nil {
		existing.TLSClientCert = req.TLSClientCert
	}
	if req.TLSClientKey != nil {
		existing.TLSClientKey = req.TLSClientKey
	}
	if req.IsActive != nil {
		existing.IsActive = *req.IsActive
	}
	if req.NATSStream != nil {
		stream, err := parseNATSStream(req.NATSStream)
		if err == nil && stream != nil && !usesJetStream(existing) {
			err = errNATSStreamNeedsJetStream
		}
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
			return
		}
		existing.NATSStream = stream
	}
	if !usesJetStream(existing) {
		// Without JetStream there are no streams to set up.
		existing.NATSStream = nil
	}
	if err := normalizeConnection(existing); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	if err := h.repo.Update(c.Request.Context(), existing); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	idStr := id.String()
	h.auditLogger.LogSuccess(c, "update", "kafka_connection", &idStr, "")

	c.JSON(http.StatusOK, gin.H{"data": existing})
}

var errNATSStreamNeedsJetStream = errors.New("nats_stream is for NATS connections with JetStream")

func usesJetStream(conn *model.KafkaConnection) bool {
	return conn.ConnectionType == "nats" && conn.NATSJetStream
}

// parseNATSStream reads nats_stream: nil for absent or null, otherwise
// the settings, with defaults for what is left out.
func parseNATSStream(raw json.RawMessage) (*model.NATSStreamSettings, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var in struct {
		Retention     *string `json:"retention"`
		Storage       *string `json:"storage"`
		Replicas      *int    `json:"replicas"`
		MaxAgeSeconds *int64  `json:"max_age_seconds"`
	}
	if err := strictJSON(raw, &in); err != nil {
		return nil, errors.New(`nats_stream must be {"retention", "storage", "replicas", "max_age_seconds"}`)
	}
	s := &model.NATSStreamSettings{Retention: "limits", Storage: "file", Replicas: 1, MaxAgeSeconds: 7 * 86400}
	if in.Retention != nil {
		s.Retention = *in.Retention
	}
	if in.Storage != nil {
		s.Storage = *in.Storage
	}
	if in.Replicas != nil {
		s.Replicas = *in.Replicas
	}
	if in.MaxAgeSeconds != nil {
		s.MaxAgeSeconds = *in.MaxAgeSeconds
	}
	switch {
	case s.Retention != "limits" && s.Retention != "interest":
		return nil, errors.New("nats_stream.retention must be limits or interest")
	case s.Storage != "file" && s.Storage != "memory":
		return nil, errors.New("nats_stream.storage must be file or memory")
	case s.Replicas < 1 || s.Replicas > 5:
		return nil, errors.New("nats_stream.replicas must be between 1 and 5")
	case s.MaxAgeSeconds < 0 || s.MaxAgeSeconds > math.MaxInt64/int64(time.Second):
		return nil, errors.New("nats_stream.max_age_seconds must be between 0 (no limit) and 9223372036")
	}
	return s, nil
}

func usesKafkaSASL(conn *model.KafkaConnection) bool {
	return conn.ConnectionType == "kafka" &&
		(conn.SecurityProtocol == "SASL_PLAINTEXT" || conn.SecurityProtocol == "SASL_SSL")
}

// normalizeConnection treats blank TLS settings as absent and validates
// the selected transport before saving the connection.
func normalizeConnection(conn *model.KafkaConnection) error {
	// Blank settings, secrets included ("" clears one), are absent.
	for _, f := range []**string{&conn.TLSCACert, &conn.TLSClientCert, &conn.TLSClientKey,
		&conn.SASLPassword, &conn.NATSToken, &conn.NATSNKeySeed, &conn.NATSCredentials} {
		if *f != nil && strings.TrimSpace(**f) == "" {
			*f = nil
		}
	}
	// A seed is one word: spaces and line ends pasted around it go.
	if conn.NATSNKeySeed != nil {
		seed := strings.TrimSpace(*conn.NATSNKeySeed)
		conn.NATSNKeySeed = &seed
	}
	if conn.Brokers == nil {
		conn.Brokers = []string{} // NOT NULL; NATS connections have none
	}
	if !usesKafkaSASL(conn) {
		for _, value := range []*string{conn.SASLMechanism, conn.SASLUsername, conn.SASLPassword} {
			if value != nil && *value != "" {
				return errors.New("SASL settings require a Kafka connection with SASL_PLAINTEXT or SASL_SSL")
			}
		}
		conn.SASLMechanism, conn.SASLUsername, conn.SASLPassword = nil, nil, nil
	}
	if conn.ConnectionType == "nats" {
		// PLAINTEXT is the legacy database default for all connections.
		if conn.SecurityProtocol != "" && conn.SecurityProtocol != "PLAINTEXT" {
			return errors.New("security_protocol is for Kafka. For NATS use nats_tls or tls:// URLs")
		}
		if err := service.ValidateNATSAuth(conn); err != nil {
			return err
		}
		return service.ValidateNATSTLS(conn)
	}
	if conn.NATSTLS {
		return errors.New("nats_tls is for NATS. For Kafka use SSL or SASL_SSL")
	}
	_, err := service.KafkaSecurityOpts(conn)
	return err
}

// DeleteConnection deletes a Kafka connection.
func (h *KafkaHandler) DeleteConnection(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid connection ID"}})
		return
	}

	var inUse *repository.ConnectionInUseError
	if err := h.repo.Delete(c.Request.Context(), id); errors.As(err, &inUse) {
		c.JSON(http.StatusConflict, model.NewErrorResponse("CONNECTION_IN_USE", err.Error()))
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	delStr := id.String()
	h.auditLogger.LogSuccess(c, "delete", "kafka_connection", &delStr, "")

	c.JSON(http.StatusOK, gin.H{"data": gin.H{"message": "deleted"}})
}

// --- Topic Browser Proxy Endpoints ---

// loadActiveConnection loads a Kafka connection by :connectionId and validates it is active.
func (h *KafkaHandler) loadActiveConnection(c *gin.Context) (*model.KafkaConnection, bool) {
	id, err := uuid.Parse(c.Param("connectionId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid connection ID"}})
		return nil, false
	}

	conn, err := h.repo.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return nil, false
	}
	if conn == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "connection not found"}})
		return nil, false
	}
	if !conn.IsActive {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "connection is not active"}})
		return nil, false
	}

	return conn, true
}

// ListTopics lists all topics for the given Kafka connection.
func (h *KafkaHandler) ListTopics(c *gin.Context) {
	conn, ok := h.loadActiveConnection(c)
	if !ok {
		return
	}

	client := service.NewKafkaDirectClient(conn, h.logger)
	topics, err := client.ListTopics(c.Request.Context())
	if err != nil {
		h.logger.Error("failed to list topics", zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if topics == nil {
		topics = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"data": topics})
}

// GetTopic returns detailed information about a specific topic.
func (h *KafkaHandler) GetTopic(c *gin.Context) {
	conn, ok := h.loadActiveConnection(c)
	if !ok {
		return
	}

	topicName := c.Param("topicName")
	if topicName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "topic name is required"}})
		return
	}

	client := service.NewKafkaDirectClient(conn, h.logger)
	detail, err := client.GetTopic(c.Request.Context(), topicName)
	if err != nil {
		h.logger.Error("failed to get topic", zap.String("topic", topicName), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": detail})
}

type produceMessageRequest struct {
	Key     *string           `json:"key"`
	Value   interface{}       `json:"value" binding:"required"`
	Headers map[string]string `json:"headers"`
}

// ProduceMessage produces a message to a topic directly via franz-go.
func (h *KafkaHandler) ProduceMessage(c *gin.Context) {
	conn, ok := h.loadActiveConnection(c)
	if !ok {
		return
	}

	topicName := c.Param("topicName")
	if topicName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "topic name is required"}})
		return
	}

	var req produceMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	client := service.NewKafkaDirectClient(conn, h.logger)
	result, err := client.ProduceMessage(c.Request.Context(), topicName, service.ProduceRequest{
		Key:     req.Key,
		Value:   req.Value,
		Headers: req.Headers,
	})
	if err != nil {
		h.logger.Error("failed to produce message", zap.String("topic", topicName), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

type consumeMessagesRequest struct {
	MaxMessages int `json:"max_messages"`
}

// ConsumeMessages fetches recent messages from a topic directly via franz-go.
func (h *KafkaHandler) ConsumeMessages(c *gin.Context) {
	conn, ok := h.loadActiveConnection(c)
	if !ok {
		return
	}

	topicName := c.Param("topicName")
	if topicName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "topic name is required"}})
		return
	}

	var req consumeMessagesRequest
	_ = c.ShouldBindJSON(&req) // optional body

	client := service.NewKafkaDirectClient(conn, h.logger)
	messages, err := client.ConsumeMessages(c.Request.Context(), topicName, req.MaxMessages)
	if err != nil {
		h.logger.Error("failed to consume messages", zap.String("topic", topicName), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if messages == nil {
		messages = []service.ConsumedMessage{}
	}
	c.JSON(http.StatusOK, gin.H{"data": messages})
}
