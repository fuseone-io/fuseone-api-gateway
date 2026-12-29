// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/spf13/viper"
)

type Config struct {
	Server   ServerConfig   `mapstructure:"server"`
	Database DatabaseConfig `mapstructure:"database"`
	Kafka    StreamDefaults `mapstructure:"kafka"` // key kept as "kafka" for backward compat with existing config files
	Webhook  WebhookConfig  `mapstructure:"webhook"`
	HTTP     HTTPConfig     `mapstructure:"http"`
	Metrics  MetricsConfig  `mapstructure:"metrics"`
	Log      LogConfig      `mapstructure:"log"`
}

// MetricsConfig sets the Prometheus listener and the console's samples.
type MetricsConfig struct {
	// Port serves /metrics, the Prometheus exposition, without
	// authentication, on a listener of its own (METRICS_PORT); 0 turns it
	// off. fuseone-gw publishes none of it.
	Port int `mapstructure:"port"`
	// RetentionDays is how long the console's per-minute samples stay
	// (METRICS_RETENTION_DAYS).
	RetentionDays int `mapstructure:"retention_days"`
	// Instance names this replica's samples (METRICS_INSTANCE); empty: the
	// host name, the pod's name in Kubernetes.
	Instance string `mapstructure:"instance"`
}

// MaxInstanceLen is a DNS name's length, as a pod's name.
const MaxInstanceLen = 253

// LogConfig sets the logs.
type LogConfig struct {
	// Access writes a line per request, the probes' excepted (LOG_ACCESS).
	Access bool `mapstructure:"access"`
}

// HTTPConfig bounds what the Event API protocols take in one request.
type HTTPConfig struct {
	// MaxBodyBytes caps a produce request body (HTTP_MAX_BODY_BYTES).
	MaxBodyBytes int64 `mapstructure:"max_body_bytes"`
	// MaxConsumeMessages caps the max_messages of a consume call
	// (HTTP_MAX_CONSUME_MESSAGES).
	MaxConsumeMessages int `mapstructure:"max_consume_messages"`
}

type WebhookConfig struct {
	// DeliveryRetentionDays is how long a finished delivery stays in the
	// delivery log (WEBHOOK_DELIVERY_RETENTION_DAYS). Pending deliveries
	// stay until they finish.
	DeliveryRetentionDays int `mapstructure:"delivery_retention_days"`
}

type ServerConfig struct {
	Port        int `mapstructure:"port"`
	IdleTimeout int `mapstructure:"idle_timeout"`
	ShutdownSec int `mapstructure:"shutdown_sec"`
	// GatewayKey is the key fuseone-gw sends with every Event API request
	// (FUSEONE_EVENT_GATEWAY_KEY, the same value in both).
	GatewayKey string `mapstructure:"gateway_key"`
	// InternalToken is the bearer token the backend sends to the
	// operational endpoints, /internal/* (FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN,
	// the same value in both). It must differ from GatewayKey.
	InternalToken string `mapstructure:"internal_token"`
	// WebSocketMaxMessageBytes is the largest message a WebSocket client may
	// send (WEBSOCKET_MAX_MESSAGE_BYTES); a larger one closes the session.
	WebSocketMaxMessageBytes int `mapstructure:"websocket_max_message_bytes"`
	// GatewayConfigKey (GATEWAY_CONFIG_KEY), the backend's, opens the
	// broker credentials and webhook secrets it seals in Postgres.
	GatewayConfigKey string `mapstructure:"gateway_config_key"`
}

// MinGatewayKeyLen counts Unicode code points, as in the Helm chart. The
// internal token has the same minimum.
const MinGatewayKeyLen = 32

// The WebSocket message limit: the default, and the range accepted.
const (
	DefaultWebSocketMaxMessageBytes = 1 << 20
	MinWebSocketMaxMessageBytes     = 1 << 10
	MaxWebSocketMaxMessageBytes     = 64 << 20
)

// The key and the token travel in HTTP request headers.
var gatewayKeyControl = regexp.MustCompile(`[[:cntrl:]]`)

// Validate checks what the server needs to start.
func (c *Config) Validate() error {
	if err := validateSecret("FUSEONE_EVENT_GATEWAY_KEY",
		"the key fuseone-gw sends with every Event API request", c.Server.GatewayKey); err != nil {
		return err
	}
	if err := validateSecret("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN",
		"the token the backend sends to the operational endpoints", c.Server.InternalToken); err != nil {
		return err
	}
	if c.Server.InternalToken == c.Server.GatewayKey {
		return fmt.Errorf("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN must differ from FUSEONE_EVENT_GATEWAY_KEY")
	}
	if n := c.Server.WebSocketMaxMessageBytes; n < MinWebSocketMaxMessageBytes || n > MaxWebSocketMaxMessageBytes {
		return fmt.Errorf("WEBSOCKET_MAX_MESSAGE_BYTES must be between %d and %d, not %d",
			MinWebSocketMaxMessageBytes, MaxWebSocketMaxMessageBytes, n)
	}
	if err := c.Kafka.validate(); err != nil {
		return err
	}
	if d := c.Webhook.DeliveryRetentionDays; d < 1 || d > 365 {
		return fmt.Errorf("WEBHOOK_DELIVERY_RETENTION_DAYS must be between 1 and 365, got %d", d)
	}
	if b := c.HTTP.MaxBodyBytes; b < 1024 || b > 64<<20 {
		return fmt.Errorf("HTTP_MAX_BODY_BYTES must be between 1024 and %d, got %d", 64<<20, b)
	}
	if n := c.HTTP.MaxConsumeMessages; n < 1 || n > 10000 {
		return fmt.Errorf("HTTP_MAX_CONSUME_MESSAGES must be between 1 and 10000, got %d", n)
	}
	return c.validateMetrics()
}

func (c *Config) validateMetrics() error {
	m := c.Metrics
	if m.Port < 0 || m.Port > 65535 {
		return fmt.Errorf("METRICS_PORT must be between 0 (off) and 65535, got %d", m.Port)
	}
	if m.Port != 0 && m.Port == c.Server.Port {
		return fmt.Errorf("METRICS_PORT must differ from SERVER_PORT (%d)", c.Server.Port)
	}
	if d := m.RetentionDays; d < 1 || d > 365 {
		return fmt.Errorf("METRICS_RETENTION_DAYS must be between 1 and 365, got %d", d)
	}
	if len(m.Instance) > MaxInstanceLen || !utf8.ValidString(m.Instance) || gatewayKeyControl.MatchString(m.Instance) {
		return fmt.Errorf("METRICS_INSTANCE must be at most %d bytes of UTF-8 without control characters", MaxInstanceLen)
	}
	return nil
}

// validate checks the stream settings. The errors name the environment
// variables (KAFKA_SESSION_TIMEOUT_MS is kafka.session_timeout_ms in the
// configuration file).
func (k StreamDefaults) validate() error {
	inRange := func(name string, v, lo, hi int) error {
		if v < lo || v > hi {
			return fmt.Errorf("%s must be between %d and %d, got %d", name, lo, hi, v)
		}
		return nil
	}
	for _, err := range []error{
		inRange("KAFKA_MAX_POLL_RECORDS", k.MaxPollRecords, 1, 10000),
		inRange("KAFKA_SESSION_TIMEOUT_MS", k.SessionTimeoutMs, 1000, 3600000),
		inRange("KAFKA_HEARTBEAT_MS", k.HeartbeatMs, 100, 3600000),
		inRange("KAFKA_MAX_MESSAGE_BYTES", k.MaxMessageBytes, 1024, 64<<20),
		inRange("KAFKA_SSE_KEEPALIVE_MS", k.SSEKeepAliveMs, 1000, 300000),
	} {
		if err != nil {
			return err
		}
	}
	if k.HeartbeatMs >= k.SessionTimeoutMs {
		return fmt.Errorf("KAFKA_HEARTBEAT_MS (%d) must be less than KAFKA_SESSION_TIMEOUT_MS (%d)", k.HeartbeatMs, k.SessionTimeoutMs)
	}
	return nil
}

// validateSecret applies the rules of a secret sent in an HTTP header. The
// errors name the variable, never its value.
func validateSecret(name, what, v string) error {
	switch {
	case v == "":
		return fmt.Errorf("%s is required: %s (for example: openssl rand -hex 32)", name, what)
	case strings.TrimSpace(v) != v:
		return fmt.Errorf("%s must not start or end with whitespace", name)
	case !utf8.ValidString(v) || gatewayKeyControl.MatchString(v):
		return fmt.Errorf("%s must be valid UTF-8 without ASCII control characters", name)
	case utf8.RuneCountInString(v) < MinGatewayKeyLen:
		return fmt.Errorf("%s must be at least %d characters", name, MinGatewayKeyLen)
	}
	return nil
}

type DatabaseConfig struct {
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Name     string `mapstructure:"name"`
	User     string `mapstructure:"user"`
	Password string `mapstructure:"password"`
	SSLMode  string `mapstructure:"sslmode"`
}

func (d DatabaseConfig) DSN() string {
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=%s",
		d.User, d.Password, d.Host, d.Port, d.Name, d.SSLMode)
}

// StreamDefaults tunes the Kafka clients of every connection, and the SSE
// keep-alive of every protocol.
type StreamDefaults struct {
	// MaxPollRecords caps the records a consumer takes from one poll.
	MaxPollRecords int `mapstructure:"max_poll_records"`
	// SessionTimeoutMs and HeartbeatMs are the consumer group's session
	// timeout and heartbeat interval.
	SessionTimeoutMs int `mapstructure:"session_timeout_ms"`
	HeartbeatMs      int `mapstructure:"heartbeat_ms"`
	// MaxMessageBytes caps the record batch a producer sends.
	MaxMessageBytes int `mapstructure:"max_message_bytes"`
	SSEKeepAliveMs  int `mapstructure:"sse_keepalive_ms"`
}

func Load() (*Config, error) {
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath(".")
	v.AddConfigPath("/etc/event-gateway")

	// Defaults
	v.SetDefault("server.port", 8090)
	v.SetDefault("server.idle_timeout", 120)
	v.SetDefault("server.shutdown_sec", 30)
	v.SetDefault("server.websocket_max_message_bytes", DefaultWebSocketMaxMessageBytes)
	v.SetDefault("database.host", "localhost")
	v.SetDefault("database.port", 5432)
	v.SetDefault("database.name", "fuseone_gateway")
	v.SetDefault("database.user", "gateway")
	v.SetDefault("database.password", "gateway")
	v.SetDefault("database.sslmode", "disable")
	v.SetDefault("kafka.max_poll_records", 100)
	v.SetDefault("kafka.session_timeout_ms", 30000)
	v.SetDefault("kafka.heartbeat_ms", 3000)
	v.SetDefault("kafka.max_message_bytes", 1048576)
	v.SetDefault("kafka.sse_keepalive_ms", 15000)
	v.SetDefault("webhook.delivery_retention_days", 7)
	v.SetDefault("http.max_body_bytes", 1<<20)
	v.SetDefault("http.max_consume_messages", 1000)
	v.SetDefault("metrics.port", 9464)
	v.SetDefault("metrics.retention_days", 30)
	v.SetDefault("log.access", true)

	// Every key can be set from the environment, in upper case with "_"
	// for "." (KAFKA_SSE_KEEPALIVE_MS for kafka.sse_keepalive_ms). Keys
	// without a default are bound by name below.
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	_ = v.BindEnv("server.port", "SERVER_PORT")
	_ = v.BindEnv("server.gateway_key", "FUSEONE_EVENT_GATEWAY_KEY")
	_ = v.BindEnv("server.internal_token", "FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN")
	_ = v.BindEnv("server.websocket_max_message_bytes", "WEBSOCKET_MAX_MESSAGE_BYTES")
	_ = v.BindEnv("metrics.instance", "METRICS_INSTANCE")
	_ = v.BindEnv("server.gateway_config_key", "GATEWAY_CONFIG_KEY")
	_ = v.BindEnv("database.host", "DB_HOST")
	_ = v.BindEnv("database.port", "DB_PORT")
	_ = v.BindEnv("database.name", "DB_NAME")
	_ = v.BindEnv("database.user", "DB_USER")
	_ = v.BindEnv("database.password", "DB_PASSWORD")
	_ = v.BindEnv("database.sslmode", "DB_SSLMODE")

	// Read config file (optional)
	_ = v.ReadInConfig()

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	return &cfg, nil
}
