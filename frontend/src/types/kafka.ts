// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export interface KafkaConnection {
  id: string
  name: string
  description: string
  connection_type: "kafka" | "nats"
  is_active: boolean
  created_by?: string
  created_at: string
  updated_at: string
  // Kafka fields
  brokers: string[]
  security_protocol: string
  sasl_mechanism?: string
  sasl_username?: string
  // Write-only: sent to set one, never read back (see *_set).
  sasl_password?: string
  sasl_password_set?: boolean
  // NATS fields
  nats_urls?: string[]
  nats_token?: string
  nats_nkey_seed?: string
  nats_credentials?: string
  nats_token_set?: boolean
  nats_nkey_seed_set?: boolean
  nats_credentials_set?: boolean
  nats_jetstream?: boolean
  nats_tls?: boolean
  // Settings of the JetStream streams the Event Gateway creates; null
  // keeps the defaults. Existing streams are used as they are.
  nats_stream?: NATSStreamSettings | null
  // TLS (Kafka SSL / SASL_SSL, NATS), PEM. The client key is write-only:
  // reads say only whether one is stored.
  tls_ca_cert?: string
  tls_client_cert?: string
  tls_client_key?: string
  has_tls_client_key?: boolean
}

export interface NATSStreamSettings {
  retention: "limits" | "interest"
  storage: "file" | "memory"
  replicas: number
  // 0 keeps messages without an age limit
  max_age_seconds: number
}

export interface KafkaTopic {
  name: string
  partitions: KafkaPartition[]
  configs?: Record<string, string>
}

export interface KafkaPartition {
  partition: number
  leader: number
  replicas: number[]
}

export interface KafkaMessage {
  topic: string
  key: string
  value: string
  partition: number
  offset: number
  headers?: Record<string, string>
}

export interface ProduceRequest {
  key?: string
  value: string
  headers?: Record<string, string>
}

export interface ConsumeRequest {
  max_messages?: number
}

export interface ConsumerGroupInfo {
  group_id: string
  state: string
  members: number
}
