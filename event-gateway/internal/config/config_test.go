// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

var testToken = strings.Repeat("t", 32)

// testKafka holds the defaults Load sets.
var testKafka = StreamDefaults{
	MaxPollRecords: 100, SessionTimeoutMs: 30000, HeartbeatMs: 3000,
	MaxMessageBytes: 1048576, SSEKeepAliveMs: 15000,
}

var testWebhook = WebhookConfig{DeliveryRetentionDays: 7}

var testHTTP = HTTPConfig{MaxBodyBytes: 1 << 20, MaxConsumeMessages: 1000}

func TestGatewayKeyFromTheEnvironment(t *testing.T) {
	t.Setenv("FUSEONE_EVENT_GATEWAY_KEY", strings.Repeat("k", 32))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", testToken)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.GatewayKey != strings.Repeat("k", 32) {
		t.Fatalf("gateway key %q", cfg.Server.GatewayKey)
	}
	if cfg.Server.InternalToken != testToken {
		t.Fatalf("internal token %q", cfg.Server.InternalToken)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
}

func TestValidateRequiresAStrongGatewayKey(t *testing.T) {
	for name, key := range map[string]string{
		"missing":     "",
		"short":       strings.Repeat("k", 31),
		"whitespace":  " " + strings.Repeat("k", 32),
		"trailing":    strings.Repeat("k", 32) + " ",
		"short UTF-8": strings.Repeat("é", 31),
		"line break":  strings.Repeat("k", 32) + "\nnext",
	} {
		cfg := Config{Server: ServerConfig{GatewayKey: key, InternalToken: testToken, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}, Kafka: testKafka, Webhook: testWebhook, HTTP: testHTTP, Metrics: testMetrics}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "FUSEONE_EVENT_GATEWAY_KEY") {
			t.Errorf("%s: %v does not name the variable", name, err)
		}
		if key != "" && strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error shows the key", name)
		}
	}
}

func TestGatewayKeyCountsCharacters(t *testing.T) {
	cfg := Config{Server: ServerConfig{GatewayKey: strings.Repeat("é", 32), InternalToken: testToken, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}, Kafka: testKafka, Webhook: testWebhook, HTTP: testHTTP, Metrics: testMetrics}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid 32-character key refused: %v", err)
	}
}

// The backend sends the internal token to the operational endpoints. It
// follows the gateway key's rules and must differ from it: fuseone-gw holds
// the key, and must not reach those endpoints with it.
func TestValidateRequiresAStrongInternalToken(t *testing.T) {
	key := strings.Repeat("k", 32)
	for name, token := range map[string]string{
		"missing":         "",
		"short":           strings.Repeat("t", 31),
		"whitespace":      " " + testToken,
		"short UTF-8":     strings.Repeat("é", 31),
		"line break":      testToken + "\nnext",
		"the gateway key": key,
	} {
		cfg := Config{Server: ServerConfig{GatewayKey: key, InternalToken: token, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}, Kafka: testKafka}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN") {
			t.Errorf("%s: %v does not name the variable", name, err)
		}
		if token != "" && strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error shows the token", name)
		}
	}
}

func setSecrets(t *testing.T) {
	t.Helper()
	t.Setenv("FUSEONE_EVENT_GATEWAY_KEY", strings.Repeat("k", 32))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", testToken)
}

func TestLoadSetsTheStreamDefaults(t *testing.T) {
	setSecrets(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kafka != testKafka {
		t.Fatalf("defaults %+v, want %+v", cfg.Kafka, testKafka)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults refused: %v", err)
	}
}

// Every setting can be set from the environment: the key in upper case,
// with "_" for ".".
func TestNestedSettingsFromTheEnvironment(t *testing.T) {
	setSecrets(t)
	t.Setenv("KAFKA_SSE_KEEPALIVE_MS", "5000")
	t.Setenv("KAFKA_MAX_POLL_RECORDS", "250")
	t.Setenv("KAFKA_SESSION_TIMEOUT_MS", "45000")
	t.Setenv("KAFKA_HEARTBEAT_MS", "4000")
	t.Setenv("KAFKA_MAX_MESSAGE_BYTES", "2097152")
	t.Setenv("SERVER_IDLE_TIMEOUT", "60")
	t.Setenv("SERVER_SHUTDOWN_SEC", "10")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := StreamDefaults{
		MaxPollRecords: 250, SessionTimeoutMs: 45000, HeartbeatMs: 4000,
		MaxMessageBytes: 2097152, SSEKeepAliveMs: 5000,
	}
	if cfg.Kafka != want {
		t.Fatalf("stream settings %+v, want %+v", cfg.Kafka, want)
	}
	if cfg.Server.IdleTimeout != 60 || cfg.Server.ShutdownSec != 10 {
		t.Fatalf("server settings %+v", cfg.Server)
	}
}

func TestValidateChecksTheStreamSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*StreamDefaults)
		env  string
	}{
		"no poll records":           {func(k *StreamDefaults) { k.MaxPollRecords = 0 }, "KAFKA_MAX_POLL_RECORDS"},
		"too many poll records":     {func(k *StreamDefaults) { k.MaxPollRecords = 10001 }, "KAFKA_MAX_POLL_RECORDS"},
		"short session":             {func(k *StreamDefaults) { k.SessionTimeoutMs = 999 }, "KAFKA_SESSION_TIMEOUT_MS"},
		"long session":              {func(k *StreamDefaults) { k.SessionTimeoutMs = 3600001 }, "KAFKA_SESSION_TIMEOUT_MS"},
		"no heartbeat":              {func(k *StreamDefaults) { k.HeartbeatMs = 99 }, "KAFKA_HEARTBEAT_MS"},
		"heartbeat past session":    {func(k *StreamDefaults) { k.HeartbeatMs = k.SessionTimeoutMs }, "KAFKA_HEARTBEAT_MS"},
		"tiny messages":             {func(k *StreamDefaults) { k.MaxMessageBytes = 1023 }, "KAFKA_MAX_MESSAGE_BYTES"},
		"huge messages":             {func(k *StreamDefaults) { k.MaxMessageBytes = 64<<20 + 1 }, "KAFKA_MAX_MESSAGE_BYTES"},
		"short keep-alive":          {func(k *StreamDefaults) { k.SSEKeepAliveMs = 999 }, "KAFKA_SSE_KEEPALIVE_MS"},
		"keep-alive over 5 minutes": {func(k *StreamDefaults) { k.SSEKeepAliveMs = 300001 }, "KAFKA_SSE_KEEPALIVE_MS"},
	} {
		k := testKafka
		tc.edit(&k)
		cfg := Config{Server: ServerConfig{GatewayKey: strings.Repeat("k", 32), InternalToken: testToken, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}, Kafka: k}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.env) {
			t.Errorf("%s: %v does not name %s", name, err, tc.env)
		}
	}
}

// Finished webhook deliveries are kept a week by default, between a day
// and a year.
func TestWebhookDeliveryRetention(t *testing.T) {
	setSecrets(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Webhook.DeliveryRetentionDays != 7 {
		t.Fatalf("default retention %d days, want 7", cfg.Webhook.DeliveryRetentionDays)
	}
	t.Setenv("WEBHOOK_DELIVERY_RETENTION_DAYS", "30")
	if cfg, err = Load(); err != nil || cfg.Webhook.DeliveryRetentionDays != 30 {
		t.Fatalf("retention from the environment: %+v (%v)", cfg.Webhook, err)
	}
	for _, days := range []int{0, 366} {
		cfg.Webhook.DeliveryRetentionDays = days
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "WEBHOOK_DELIVERY_RETENTION_DAYS") {
			t.Fatalf("%d days: %v", days, err)
		}
	}
}

// A produce body or WebSocket frame takes up to 1 MiB by default, and a
// consume call up to 1000 messages.
func TestHTTPLimits(t *testing.T) {
	setSecrets(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTP != testHTTP {
		t.Fatalf("defaults %+v, want %+v", cfg.HTTP, testHTTP)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTP_MAX_BODY_BYTES", "2048")
	t.Setenv("HTTP_MAX_CONSUME_MESSAGES", "50")
	if cfg, err = Load(); err != nil || cfg.HTTP != (HTTPConfig{MaxBodyBytes: 2048, MaxConsumeMessages: 50}) {
		t.Fatalf("limits from the environment: %+v (%v)", cfg.HTTP, err)
	}
	for name, h := range map[string]HTTPConfig{
		"HTTP_MAX_BODY_BYTES":        {MaxBodyBytes: 1023, MaxConsumeMessages: 1},
		"HTTP_MAX_BODY_BYTES ":       {MaxBodyBytes: 64<<20 + 1, MaxConsumeMessages: 1},
		"HTTP_MAX_CONSUME_MESSAGES":  {MaxBodyBytes: 1024, MaxConsumeMessages: 0},
		"HTTP_MAX_CONSUME_MESSAGES ": {MaxBodyBytes: 1024, MaxConsumeMessages: 10001},
	} {
		cfg.HTTP = h
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(name)) {
			t.Errorf("%+v: %v", h, err)
		}
	}
}

var testMetrics = MetricsConfig{Port: 9464, RetentionDays: 30}

func TestMetricsSettings(t *testing.T) {
	setSecrets(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Metrics != testMetrics {
		t.Fatalf("defaults %+v, want %+v", cfg.Metrics, testMetrics)
	}
	if !cfg.Log.Access {
		t.Fatal("access logs are off by default")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRICS_PORT", "0")
	t.Setenv("METRICS_RETENTION_DAYS", "7")
	t.Setenv("METRICS_INSTANCE", "eg-2")
	t.Setenv("LOG_ACCESS", "false")
	if cfg, err = Load(); err != nil || cfg.Metrics != (MetricsConfig{Port: 0, RetentionDays: 7, Instance: "eg-2"}) || cfg.Log.Access {
		t.Fatalf("from the environment: %+v %+v (%v)", cfg.Metrics, cfg.Log, err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("metrics listener off: %v", err)
	}
	for _, tc := range []struct {
		m    MetricsConfig
		name string
	}{
		{MetricsConfig{Port: -1, RetentionDays: 30}, "METRICS_PORT"},
		{MetricsConfig{Port: 65536, RetentionDays: 30}, "METRICS_PORT"},
		{MetricsConfig{Port: 8090, RetentionDays: 30}, "METRICS_PORT"},
		{MetricsConfig{Port: 9464, RetentionDays: 0}, "METRICS_RETENTION_DAYS"},
		{MetricsConfig{Port: 9464, RetentionDays: 366}, "METRICS_RETENTION_DAYS"},
		{MetricsConfig{Port: 9464, RetentionDays: 30, Instance: strings.Repeat("a", 254)}, "METRICS_INSTANCE"},
		{MetricsConfig{Port: 9464, RetentionDays: 30, Instance: "eg\n0"}, "METRICS_INSTANCE"},
	} {
		cfg.Server.Port = 8090
		cfg.Metrics = tc.m
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%+v: %v", tc.m, err)
		}
	}
}

func TestWebSocketFrameLimit(t *testing.T) {
	t.Setenv("FUSEONE_EVENT_GATEWAY_KEY", strings.Repeat("k", 32))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", testToken)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.WebSocketMaxMessageBytes != 1<<20 {
		t.Fatalf("default %d", cfg.Server.WebSocketMaxMessageBytes)
	}
	t.Setenv("WEBSOCKET_MAX_MESSAGE_BYTES", "65536")
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.WebSocketMaxMessageBytes != 65536 {
		t.Fatalf("from the environment %d", cfg.Server.WebSocketMaxMessageBytes)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, -1, 1023, 64<<20 + 1} {
		cfg.Server.WebSocketMaxMessageBytes = n
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "WEBSOCKET_MAX_MESSAGE_BYTES") {
			t.Errorf("%d: %v", n, err)
		}
	}
	for _, n := range []int{1024, 64 << 20} {
		cfg.Server.WebSocketMaxMessageBytes = n
		if err := cfg.Validate(); err != nil {
			t.Errorf("%d: %v", n, err)
		}
	}
}

func TestGatewayConfigKeyFromTheEnvironment(t *testing.T) {
	setSecrets(t)
	t.Setenv("GATEWAY_CONFIG_KEY", "config-key")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.GatewayConfigKey != "config-key" {
		t.Fatalf("GATEWAY_CONFIG_KEY %q", cfg.Server.GatewayConfigKey)
	}
}
