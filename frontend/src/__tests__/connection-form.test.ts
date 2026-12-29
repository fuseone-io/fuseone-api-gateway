// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import {
  buildConnectionPayload,
  connectionUsesTLS,
  emptyConnectionForm,
  formFromConnection,
  natsAuthMissing,
  storedSecrets,
  natsStreamError,
  type ConnectionForm,
} from "@/lib/connection-form"
import type { KafkaConnection } from "@/types/kafka"

const CA = "-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----"
const CERT = "-----BEGIN CERTIFICATE-----\nleaf\n-----END CERTIFICATE-----"
const KEY = "-----BEGIN PRIVATE KEY-----\nk\n-----END PRIVATE KEY-----"

function kafka(over: Partial<ConnectionForm>): ConnectionForm {
  return { ...emptyConnectionForm, name: "c", brokers: "k:9093", ...over }
}

function nats(over: Partial<ConnectionForm>): ConnectionForm {
  return { ...emptyConnectionForm, connection_type: "nats", name: "n", nats_urls: "nats://n:4222", ...over }
}

describe("connectionUsesTLS", () => {
  it("follows the Kafka protocol", () => {
    expect(connectionUsesTLS(kafka({ security_protocol: "PLAINTEXT" }))).toBe(false)
    expect(connectionUsesTLS(kafka({ security_protocol: "SASL_PLAINTEXT" }))).toBe(false)
    expect(connectionUsesTLS(kafka({ security_protocol: "SSL" }))).toBe(true)
    expect(connectionUsesTLS(kafka({ security_protocol: "SASL_SSL" }))).toBe(true)
  })

  it("follows the NATS switch or a tls:// URL", () => {
    expect(connectionUsesTLS(nats({}))).toBe(false)
    expect(connectionUsesTLS(nats({ nats_tls: true }))).toBe(true)
    expect(connectionUsesTLS(nats({ nats_urls: "nats://a:4222, TLS://b:4222" }))).toBe(true)
  })
})

describe("buildConnectionPayload", () => {
  it("sends the TLS settings of a TLS protocol", () => {
    const p = buildConnectionPayload(kafka({ security_protocol: "SSL", tls_ca_cert: CA, tls_client_cert: CERT, tls_client_key: KEY }))
    expect(p).toMatchObject({ security_protocol: "SSL", tls_ca_cert: CA, tls_client_cert: CERT, tls_client_key: KEY })
    expect(p).not.toHaveProperty("sasl_password")
  })

  it("keeps a stored key when none is typed", () => {
    const p = buildConnectionPayload(kafka({ security_protocol: "SSL", tls_client_cert: CERT, tls_client_key: "" }))
    expect(p.tls_client_cert).toBe(CERT)
    expect(p).not.toHaveProperty("tls_client_key")
  })

  it("clears the key with the certificate", () => {
    const p = buildConnectionPayload(kafka({ security_protocol: "SSL", tls_ca_cert: CA, tls_client_cert: "" }))
    expect(p).toMatchObject({ tls_ca_cert: CA, tls_client_cert: "", tls_client_key: "" })
  })

  it("clears TLS settings when the connection does not use TLS", () => {
    for (const form of [
      kafka({ security_protocol: "PLAINTEXT", tls_ca_cert: CA, tls_client_cert: CERT, tls_client_key: KEY }),
      nats({ tls_ca_cert: CA }),
    ]) {
      expect(buildConnectionPayload(form)).toMatchObject({ tls_ca_cert: "", tls_client_cert: "", tls_client_key: "" })
    }
  })

  it("sends SASL settings only with a SASL protocol", () => {
    const sasl = buildConnectionPayload(kafka({ security_protocol: "SASL_SSL", sasl_mechanism: "SCRAM-SHA-512", sasl_username: "u", sasl_password: "pw" }))
    expect(sasl).toMatchObject({ sasl_mechanism: "SCRAM-SHA-512", sasl_username: "u", sasl_password: "pw" })
    const plain = buildConnectionPayload(kafka({ security_protocol: "SSL", sasl_username: "u", sasl_password: "pw" }))
    expect(plain).not.toHaveProperty("sasl_password")
  })

  it("sends NATS TLS settings with the switch or a tls:// URL", () => {
    expect(buildConnectionPayload(nats({ nats_tls: true, tls_ca_cert: CA }))).toMatchObject({ nats_tls: true, tls_ca_cert: CA })
    expect(buildConnectionPayload(nats({ nats_urls: "tls://n:4222", tls_ca_cert: CA }))).toMatchObject({ nats_urls: ["tls://n:4222"], tls_ca_cert: CA })
  })

  it("splits brokers and URLs", () => {
    expect(buildConnectionPayload(kafka({ brokers: " a:1, ,b:2 " })).brokers).toEqual(["a:1", "b:2"])
    expect(buildConnectionPayload(nats({ nats_urls: "nats://a:1,nats://b:2" })).nats_urls).toEqual(["nats://a:1", "nats://b:2"])
  })
})

describe("formFromConnection", () => {
  it("loads TLS settings and never a key", () => {
    const conn = {
      id: "1", name: "c", description: "", connection_type: "kafka", is_active: true,
      created_at: "", updated_at: "", brokers: ["k:1"], security_protocol: "SSL",
      tls_ca_cert: CA, tls_client_cert: CERT, has_tls_client_key: true,
    } as KafkaConnection
    const form = formFromConnection(conn)
    expect(form).toMatchObject({ tls_ca_cert: CA, tls_client_cert: CERT, tls_client_key: "" })
  })
})

describe("write-only credentials", () => {
  it("never fills the form with a secret, and says which are stored", () => {
    const conn = {
      id: "c", name: "n", description: "", connection_type: "nats", is_active: true,
      created_at: "", updated_at: "", brokers: [], security_protocol: "", nats_urls: ["nats://n:4222"],
      nats_token_set: true, nats_nkey_seed_set: false, nats_credentials_set: true,
      sasl_password_set: false, has_tls_client_key: true,
    } as KafkaConnection
    const form = formFromConnection(conn)
    expect(form.nats_token).toBe("")
    expect(form.nats_credentials).toBe("")
    expect(storedSecrets(conn)).toEqual({
      sasl_password: false, nats_token: true, nats_nkey_seed: false, nats_credentials: true, tls_client_key: true,
    })
    expect(storedSecrets(undefined)).toEqual({
      sasl_password: false, nats_token: false, nats_nkey_seed: false, nats_credentials: false, tls_client_key: false,
    })
  })

  it("keeps a stored password when the field is left empty", () => {
    const p = buildConnectionPayload(kafka({ security_protocol: "SASL_SSL", sasl_username: "u", sasl_password: "" }))
    expect(p).toMatchObject({ sasl_mechanism: "PLAIN", sasl_username: "u" })
    expect(p).not.toHaveProperty("sasl_password")
  })
})

describe("NATS authentication", () => {
  const stored = (over: Partial<KafkaConnection>) => ({
    id: "c", name: "n", description: "", connection_type: "nats", is_active: true,
    created_at: "", updated_at: "", brokers: [], security_protocol: "", nats_urls: ["nats://n:4222"],
    nats_token_set: false, nats_nkey_seed_set: false, nats_credentials_set: false,
    sasl_password_set: false, has_tls_client_key: false, ...over,
  }) as KafkaConnection

  it("starts on the stored method", () => {
    expect(emptyConnectionForm.nats_auth).toBe("none")
    expect(formFromConnection(stored({})).nats_auth).toBe("none")
    expect(formFromConnection(stored({ nats_token_set: true })).nats_auth).toBe("token")
    expect(formFromConnection(stored({ nats_nkey_seed_set: true })).nats_auth).toBe("nkey")
    expect(formFromConnection(stored({ nats_credentials_set: true })).nats_auth).toBe("credentials")
  })

  it.each([
    { nats_token_set: true, nats_nkey_seed_set: true },
    { nats_token_set: true, nats_credentials_set: true },
    { nats_nkey_seed_set: true, nats_credentials_set: true },
    { nats_token_set: true, nats_nkey_seed_set: true, nats_credentials_set: true },
  ])("requires a choice before editing a legacy connection with %o", (flags) => {
    const conn = stored(flags)
    const form = { ...formFromConnection(conn), description: "edited" }
    expect(natsAuthMissing(form, storedSecrets(conn))).toBe(true)
    const payload = buildConnectionPayload(form)
    for (const key of ["nats_token", "nats_nkey_seed", "nats_credentials"]) {
      expect(payload).not.toHaveProperty(key)
    }
  })

  it("lets an explicit choice resolve stored methods without changing JetStream", () => {
    const conn = stored({
      nats_token_set: true, nats_nkey_seed_set: true, nats_jetstream: true,
      nats_stream: { storage: "memory", retention: "limits", replicas: 2, max_age_seconds: 3600 },
    })
    const form = formFromConnection(conn)
    const keepToken = { ...form, nats_auth: "token" as const }
    expect(natsAuthMissing(keepToken, storedSecrets(conn))).toBe(false)
    const payload = buildConnectionPayload(keepToken)
    expect(payload).not.toHaveProperty("nats_token")
    expect(payload).toMatchObject({ nats_nkey_seed: "", nats_credentials: "", nats_stream: conn.nats_stream })
    expect(natsAuthMissing({ ...form, nats_auth: "credentials" }, storedSecrets(conn))).toBe(true)
    expect(buildConnectionPayload({ ...form, nats_auth: "none" })).toMatchObject({
      nats_token: "", nats_nkey_seed: "", nats_credentials: "",
    })
  })

  it("sends the chosen method and clears the others", () => {
    const creds = "-----BEGIN NATS USER JWT-----\nj\n------END NATS USER JWT------"
    const p = buildConnectionPayload(nats({ nats_auth: "credentials", nats_credentials: creds, nats_token: "left over" }))
    expect(p).toMatchObject({ nats_credentials: creds, nats_token: "", nats_nkey_seed: "" })
  })

  it("keeps the stored value of the chosen method when none is typed", () => {
    const p = buildConnectionPayload(nats({ nats_auth: "token" }))
    expect(p).not.toHaveProperty("nats_token")
    expect(p).toMatchObject({ nats_nkey_seed: "", nats_credentials: "" })
  })

  it("clears them all without authentication", () => {
    const p = buildConnectionPayload(nats({ nats_auth: "none", nats_token: "typed" }))
    expect(p).toMatchObject({ nats_token: "", nats_nkey_seed: "", nats_credentials: "" })
  })

  it("needs a value for a method without one stored", () => {
    const conn = stored({ nats_token_set: true })
    expect(natsAuthMissing(nats({ nats_auth: "token" }), storedSecrets(conn))).toBe(false)
    expect(natsAuthMissing(nats({ nats_auth: "credentials" }), storedSecrets(conn))).toBe(true)
    expect(natsAuthMissing(nats({ nats_auth: "credentials", nats_credentials: " " }), storedSecrets(conn))).toBe(true)
    expect(natsAuthMissing(nats({ nats_auth: "credentials", nats_credentials: "c" }), storedSecrets(conn))).toBe(false)
    expect(natsAuthMissing(nats({ nats_auth: "none" }), storedSecrets(undefined))).toBe(false)
    expect(natsAuthMissing(kafka({}), storedSecrets(undefined))).toBe(false)
  })
})

describe("JetStream stream settings", () => {
  it("are off by default, and clear the stored ones", () => {
    const form = nats({ nats_jetstream: true })
    expect(form.nats_stream_custom).toBe(false)
    expect(buildConnectionPayload(form).nats_stream).toBeNull()
  })

  it("send what the form sets, the age in seconds", () => {
    const payload = buildConnectionPayload(nats({
      nats_jetstream: true, nats_stream_custom: true,
      nats_stream_retention: "interest", nats_stream_storage: "memory",
      nats_stream_replicas: "3", nats_stream_max_age_days: "1.5",
    }))
    expect(payload.nats_stream).toEqual({ retention: "interest", storage: "memory", replicas: 3, max_age_seconds: 129600 })
  })

  it("are not sent without JetStream", () => {
    expect(buildConnectionPayload(nats({ nats_stream_custom: true })).nats_stream).toBeUndefined()
    expect(buildConnectionPayload(kafka({})).nats_stream).toBeUndefined()
  })

  it("load from a connection", () => {
    const form = formFromConnection({
      id: "c", name: "n", description: "", connection_type: "nats", nats_jetstream: true, is_active: true,
      security_protocol: "PLAINTEXT", brokers: [], created_at: "", updated_at: "",
      nats_stream: { retention: "limits", storage: "file", replicas: 2, max_age_seconds: 0 },
    } as KafkaConnection)
    expect(form).toMatchObject({
      nats_stream_custom: true, nats_stream_retention: "limits", nats_stream_storage: "file",
      nats_stream_replicas: "2", nats_stream_max_age_days: "0",
    })
    expect(formFromConnection({ ...emptyConnectionForm, id: "c", brokers: [] } as unknown as KafkaConnection))
      .toMatchObject({ nats_stream_custom: false, nats_stream_replicas: "1", nats_stream_max_age_days: "7" })
  })

  it("refuse what the API refuses", () => {
    const custom = (over: Partial<ConnectionForm>) => nats({ nats_jetstream: true, nats_stream_custom: true, ...over })
    expect(natsStreamError(custom({}))).toBeNull()
    for (const replicas of ["0", "6", "1.5", ""]) {
      expect(natsStreamError(custom({ nats_stream_replicas: replicas })), replicas).toBe("natsStreamReplicasInvalid")
    }
    for (const days of ["-1", "x", ""]) {
      expect(natsStreamError(custom({ nats_stream_max_age_days: days })), days).toBe("natsStreamMaxAgeInvalid")
    }
    expect(natsStreamError(nats({ nats_stream_replicas: "9" }))).toBeNull()
  })
})

it("rejects a positive age rounded to no limit and a duration overflow", () => {
  const age = (days: string) => natsStreamError(nats({
    nats_jetstream: true, nats_stream_custom: true, nats_stream_max_age_days: days,
  }))
  expect(age("0")).toBeNull()
  expect(age("0.00001")).toBeNull()
  for (const days of ["0.000001", "106752", "213504"]) {
    expect(age(days), days).toBe("natsStreamMaxAgeInvalid")
  }
})
