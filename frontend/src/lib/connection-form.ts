// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { KafkaConnection, NATSStreamSettings } from "@/types/kafka"

// The settings a Kafka or NATS connection form edits, and the payload the
// connections API takes. The API refuses settings the connection would not
// use (TLS material without TLS), so the payload clears them.

export const SECURITY_PROTOCOLS = ["PLAINTEXT", "SSL", "SASL_PLAINTEXT", "SASL_SSL"]
export const SASL_MECHANISMS = ["PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512"]

// A NATS connection authenticates one way: a token, a user nkey seed, or
// the content of a .creds file.
export const NATS_AUTH_METHODS = ["none", "token", "nkey", "credentials"] as const
export type NatsAuth = (typeof NATS_AUTH_METHODS)[number]
const NATS_AUTH_FIELDS = {
  token: "nats_token",
  nkey: "nats_nkey_seed",
  credentials: "nats_credentials",
} as const

export interface ConnectionForm {
  connection_type: "kafka" | "nats"
  name: string
  description: string
  is_active: boolean
  // Kafka
  brokers: string
  security_protocol: string
  sasl_mechanism: string
  sasl_username: string
  sasl_password: string
  // NATS
  nats_urls: string
  // An empty selection requires a choice. "none" explicitly clears all methods.
  nats_auth: NatsAuth | ""
  nats_token: string
  nats_nkey_seed: string
  nats_credentials: string
  nats_jetstream: boolean
  nats_tls: boolean
  // JetStream: settings for the streams the Event Gateway creates, or
  // the defaults when off.
  nats_stream_custom: boolean
  nats_stream_retention: NATSStreamSettings["retention"]
  nats_stream_storage: NATSStreamSettings["storage"]
  nats_stream_replicas: string
  nats_stream_max_age_days: string
  // TLS (PEM). The key and the credentials above are write-only: the
  // form starts them empty, and empty keeps the stored value.
  tls_ca_cert: string
  tls_client_cert: string
  tls_client_key: string
}

export const emptyConnectionForm: ConnectionForm = {
  connection_type: "kafka",
  name: "",
  description: "",
  is_active: true,
  brokers: "",
  security_protocol: "PLAINTEXT",
  sasl_mechanism: "PLAIN",
  sasl_username: "",
  sasl_password: "",
  nats_urls: "",
  nats_auth: "none",
  nats_token: "",
  nats_nkey_seed: "",
  nats_credentials: "",
  nats_jetstream: false,
  nats_tls: false,
  nats_stream_custom: false,
  nats_stream_retention: "limits",
  nats_stream_storage: "file",
  nats_stream_replicas: "1",
  nats_stream_max_age_days: "7",
  tls_ca_cert: "",
  tls_client_cert: "",
  tls_client_key: "",
}

export function isSaslProtocol(protocol: string): boolean {
  return protocol === "SASL_PLAINTEXT" || protocol === "SASL_SSL"
}

export function splitList(value: string): string[] {
  return value.split(",").map((v) => v.trim()).filter(Boolean)
}

// connectionUsesTLS says whether the clients will connect with TLS: the
// Kafka protocol SSL or SASL_SSL, or for NATS the switch or a tls:// URL.
export function connectionUsesTLS(form: ConnectionForm): boolean {
  if (form.connection_type === "nats") {
    return form.nats_tls || splitList(form.nats_urls).some((u) => u.toLowerCase().startsWith("tls://"))
  }
  return form.security_protocol === "SSL" || form.security_protocol === "SASL_SSL"
}

const DAY = 86400
// Largest whole number of seconds that fits a Go time.Duration.
const MAX_AGE_SECONDS = 9_223_372_036

export function formFromConnection(conn: KafkaConnection): ConnectionForm {
  const stream = conn.nats_stream
  const methods = storedNatsMethods(storedSecrets(conn))
  return {
    connection_type: conn.connection_type || "kafka",
    name: conn.name,
    description: conn.description || "",
    is_active: conn.is_active,
    brokers: (conn.brokers || []).join(", "),
    security_protocol: conn.security_protocol || "PLAINTEXT",
    sasl_mechanism: conn.sasl_mechanism || "PLAIN",
    sasl_username: conn.sasl_username || "",
    sasl_password: "",
    nats_urls: (conn.nats_urls || []).join(", "),
    nats_auth: methods.length > 1 ? "" : methods[0] ?? "none",
    nats_token: "",
    nats_nkey_seed: "",
    nats_credentials: "",
    nats_jetstream: conn.nats_jetstream || false,
    nats_tls: conn.nats_tls || false,
    nats_stream_custom: !!stream,
    nats_stream_retention: stream?.retention ?? emptyConnectionForm.nats_stream_retention,
    nats_stream_storage: stream?.storage ?? emptyConnectionForm.nats_stream_storage,
    nats_stream_replicas: stream ? String(stream.replicas) : emptyConnectionForm.nats_stream_replicas,
    nats_stream_max_age_days: stream ? String(stream.max_age_seconds / DAY) : emptyConnectionForm.nats_stream_max_age_days,
    tls_ca_cert: conn.tls_ca_cert || "",
    tls_client_cert: conn.tls_client_cert || "",
    tls_client_key: "",
  }
}

export type SecretField = "sasl_password" | "nats_token" | "nats_nkey_seed" | "nats_credentials" | "tls_client_key"

// storedSecrets says which write-only fields the connection has stored.
export function storedSecrets(conn: KafkaConnection | undefined): Record<SecretField, boolean> {
  return {
    sasl_password: !!conn?.sasl_password_set,
    nats_token: !!conn?.nats_token_set,
    nats_nkey_seed: !!conn?.nats_nkey_seed_set,
    nats_credentials: !!conn?.nats_credentials_set,
    tls_client_key: !!conn?.has_tls_client_key,
  }
}

// Older connections can have more than one method stored.
export function storedNatsMethods(stored: Record<SecretField, boolean>) {
  return NATS_AUTH_METHODS.filter((method) => method !== "none" && stored[NATS_AUTH_FIELDS[method]])
}

export function buildConnectionPayload(form: ConnectionForm): Partial<KafkaConnection> {
  const payload: Partial<KafkaConnection> = {
    connection_type: form.connection_type,
    name: form.name.trim(),
    description: form.description.trim(),
    is_active: form.is_active,
  }

  if (form.connection_type === "kafka") {
    payload.brokers = splitList(form.brokers)
    payload.security_protocol = form.security_protocol
    if (isSaslProtocol(form.security_protocol)) {
      payload.sasl_mechanism = form.sasl_mechanism
      payload.sasl_username = form.sasl_username
      if (form.sasl_password) payload.sasl_password = form.sasl_password
    }
  } else {
    payload.nats_urls = splitList(form.nats_urls)
    // The chosen method's value, if typed (empty keeps the stored one);
    // the other methods are cleared.
    if (form.nats_auth) {
      for (const [method, field] of Object.entries(NATS_AUTH_FIELDS)) {
        if (method !== form.nats_auth) payload[field] = ""
        else if (form[field].trim()) payload[field] = form[field]
      }
    }
    payload.nats_jetstream = form.nats_jetstream
    payload.nats_tls = form.nats_tls
    if (form.nats_jetstream) {
      payload.nats_stream = form.nats_stream_custom
        ? {
            retention: form.nats_stream_retention,
            storage: form.nats_stream_storage,
            replicas: Number(form.nats_stream_replicas),
            max_age_seconds: Math.round(Number(form.nats_stream_max_age_days) * DAY),
          }
        : null
    }
  }

  if (!connectionUsesTLS(form)) {
    payload.tls_ca_cert = ""
    payload.tls_client_cert = ""
    payload.tls_client_key = ""
    return payload
  }
  payload.tls_ca_cert = form.tls_ca_cert.trim()
  payload.tls_client_cert = form.tls_client_cert.trim()
  if (!payload.tls_client_cert) {
    payload.tls_client_key = ""
  } else if (form.tls_client_key.trim()) {
    payload.tls_client_key = form.tls_client_key.trim()
  }
  return payload
}

// Require an explicit choice for legacy connections and a typed or stored
// value for any method that uses a secret.
export function natsAuthMissing(form: ConnectionForm, stored: Record<SecretField, boolean>): boolean {
  if (form.connection_type !== "nats" || form.nats_auth === "none") return false
  if (!form.nats_auth) return true
  const field = NATS_AUTH_FIELDS[form.nats_auth]
  return !form[field].trim() && !stored[field]
}

// natsStreamError names what is wrong in custom stream settings, as a key
// of the connections messages, or null.
export function natsStreamError(form: ConnectionForm): "natsStreamReplicasInvalid" | "natsStreamMaxAgeInvalid" | null {
  if (form.connection_type !== "nats" || !form.nats_jetstream || !form.nats_stream_custom) return null
  if (!/^[1-5]$/.test(form.nats_stream_replicas.trim())) return "natsStreamReplicasInvalid"
  const days = form.nats_stream_max_age_days.trim()
  if (!/^\d+(\.\d+)?$/.test(days)) return "natsStreamMaxAgeInvalid"
  const seconds = Math.round(Number(days) * DAY)
  // Only an explicit zero may turn off age-based expiry.
  if (seconds > MAX_AGE_SECONDS || (seconds === 0 && /[1-9]/.test(days))) return "natsStreamMaxAgeInvalid"
  return null
}
