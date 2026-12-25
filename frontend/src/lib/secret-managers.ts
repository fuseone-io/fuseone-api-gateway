// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { GatewaySecretManager, SaveSecretManagerRequest } from "@/types/api"

export type ManagerType = "vault" | "aws" | "gcp"

/** The managers the gateway resolves `$secret://` references with. */
export const MANAGER_TYPE_LABELS: Record<ManagerType, { label: string; description: string }> = {
  vault: { label: "HashiCorp Vault", description: "Store secrets in HashiCorp Vault" },
  aws: { label: "AWS Secrets Manager", description: "Store secrets in AWS Secrets Manager" },
  gcp: { label: "GCP Secret Manager", description: "Store secrets in Google Cloud Secret Manager" },
}

export function isManagerType(type: string): type is ManagerType {
  return Object.hasOwn(MANAGER_TYPE_LABELS, type)
}

export interface ManagerField {
  key: string
  required?: boolean
  /** A credential: write-only, kept when left empty on an edit. */
  secret?: boolean
  placeholder: string
}

export const MANAGER_FIELDS: Record<ManagerType, ManagerField[]> = {
  vault: [
    { key: "uri", required: true, placeholder: "https://vault.example.com" },
    { key: "prefix", required: true, placeholder: "kv/apisix" },
    { key: "token", required: true, secret: true, placeholder: "hvs.xxxxx or $env://VAULT_TOKEN" },
    { key: "namespace", placeholder: "admin" },
  ],
  aws: [
    { key: "region", required: true, placeholder: "us-east-1" },
    { key: "access_key_id", required: true, placeholder: "AKIA... or $env://AWS_ACCESS_KEY_ID" },
    { key: "secret_access_key", required: true, secret: true, placeholder: "or $env://AWS_SECRET_ACCESS_KEY" },
    { key: "session_token", secret: true, placeholder: "" },
    { key: "endpoint_url", placeholder: "https://secretsmanager.us-east-1.amazonaws.com" },
  ],
  gcp: [],
}

/**
 * How a manager authenticates: with credentials configured here, or with
 * the identity of the workload each data plane runs as (AWS IRSA, ECS or
 * instance role; GCP workload identity; Vault Kubernetes auth).
 */
export type ManagerAuth = "static" | "workload"

export const WORKLOAD_IDENTITY = "workload_identity"

/** The settings of a manager with workload identity: none is a credential. */
export const WORKLOAD_FIELDS: Record<ManagerType, ManagerField[]> = {
  vault: [
    { key: "uri", required: true, placeholder: "https://vault.example.com" },
    { key: "prefix", required: true, placeholder: "kv/apisix" },
    { key: "role", required: true, placeholder: "fuseone-gw" },
    { key: "auth_mount", placeholder: "kubernetes" },
    { key: "namespace", placeholder: "admin" },
  ],
  aws: [
    { key: "region", required: true, placeholder: "us-east-1" },
    { key: "role_arn", placeholder: "arn:aws:iam::123456789012:role/secrets-reader" },
    { key: "endpoint_url", placeholder: "https://secretsmanager.us-east-1.amazonaws.com" },
  ],
  gcp: [
    { key: "project_id", placeholder: "my-project" },
    { key: "service_account", placeholder: "default" },
  ],
}

export function managerFields(type: ManagerType, auth: ManagerAuth): ManagerField[] {
  return (auth === "workload" ? WORKLOAD_FIELDS : MANAGER_FIELDS)[type]
}

/** A GCP manager carries its service account, or the gateway reads it from a file. */
export type GcpSource = "account" | "file"

export interface ManagerForm {
  type: ManagerType
  name: string
  desc: string
  auth: ManagerAuth
  /** The settings of the fields shown, by key. */
  fields: Record<string, string>
  /** GCP: where the gateway gets the service account from. */
  gcpSource: GcpSource
  /** GCP: the service account JSON file. */
  serviceAccount: string
  /** GCP: the path of the service account file on the gateway. */
  authFile: string
  /** Editing a stored manager: credentials left empty are kept. */
  editing?: { secretsSet: string[]; authConfig?: Record<string, unknown> }
  /** Settings the form does not show (timeout, ssl_verify, auth_file...): kept as they are. */
  extra: Record<string, unknown>
  /** Optional credentials to remove. */
  clear: string[]
}

export function emptyManagerForm(): ManagerForm {
  return {
    type: "vault",
    name: "",
    desc: "",
    auth: "static",
    fields: {},
    gcpSource: "account",
    serviceAccount: "",
    authFile: "",
    extra: {},
    clear: [],
  }
}

export function formFromManager(m: GatewaySecretManager): ManagerForm {
  const fields: Record<string, string> = {}
  const extra: Record<string, unknown> = {}
  // either method's fields: switching drops what the other one used
  const shown = new Set([...MANAGER_FIELDS[m.type], ...WORKLOAD_FIELDS[m.type]].map((f) => f.key))
  for (const [k, v] of Object.entries(m.config)) {
    if (k === "id" || k === "auth_config" || k === "auth_method") continue
    if (k === "auth_file" && m.type === "gcp") continue
    if (shown.has(k) && typeof v === "string") fields[k] = v
    else extra[k] = v
  }
  const authFile = m.type === "gcp" ? m.config.auth_file : undefined
  return {
    type: m.type,
    name: m.name,
    desc: m.desc ?? "",
    auth: m.config.auth_method === WORKLOAD_IDENTITY ? "workload" : "static",
    fields,
    // the gateway uses auth_config when a manager has both
    gcpSource: !m.config.auth_config && typeof authFile === "string" ? "file" : "account",
    serviceAccount: "",
    authFile: !m.config.auth_config && typeof authFile === "string" ? authFile : "",
    extra,
    clear: [],
    editing: {
      secretsSet: m.secrets_set,
      authConfig: m.config.auth_config as Record<string, unknown> | undefined,
    },
  }
}

export type ManagerFormField = "name" | "serviceAccount" | string

const GCP_KEYS = ["client_email", "private_key", "project_id", "token_uri"]

/** The request that saves the form, or the first invalid field. */
export function managerRequest(
  form: ManagerForm,
):
  | { ok: true; type: ManagerType; name: string; body: SaveSecretManagerRequest }
  | { ok: false; field: ManagerFormField } {
  const name = form.name.trim()
  if (!/^[A-Za-z0-9_.-]{1,64}$/.test(name)) return { ok: false, field: "name" }
  const config: Record<string, unknown> = { ...form.extra }
  if (form.auth === "workload") {
    config.auth_method = WORKLOAD_IDENTITY
    for (const f of WORKLOAD_FIELDS[form.type]) {
      const v = (form.fields[f.key] ?? "").trim()
      if (!v) {
        if (f.required) return { ok: false, field: f.key }
        continue
      }
      if (f.key === "uri" && !/^https?:\/\/[^/\s]+/.test(v)) return { ok: false, field: f.key }
      config[f.key] = v
    }
    return { ok: true, type: form.type, name, body: { desc: form.desc.trim(), config } }
  }
  if (form.type === "gcp") {
    const text = form.serviceAccount.trim()
    delete config.auth_file
    if (form.gcpSource === "file") {
      // the gateway reads the key from a file: the stored one goes away
      const path = form.authFile.trim()
      if (!path) return { ok: false, field: "authFile" }
      config.auth_file = path
    } else if (!text && form.editing?.authConfig) {
      config.auth_config = form.editing.authConfig
    } else {
      let sa: Record<string, unknown>
      try {
        sa = JSON.parse(text)
      } catch {
        return { ok: false, field: "serviceAccount" }
      }
      if (!sa || typeof sa !== "object" || !["client_email", "private_key", "project_id"].every((k) => typeof sa[k] === "string" && sa[k])) {
        return { ok: false, field: "serviceAccount" }
      }
      config.auth_config = Object.fromEntries(GCP_KEYS.filter((k) => typeof sa[k] === "string").map((k) => [k, sa[k]]))
    }
  } else {
    for (const f of MANAGER_FIELDS[form.type]) {
      const v = (form.fields[f.key] ?? "").trim()
      const kept = f.secret && form.editing?.secretsSet.includes(f.key)
      if (!v) {
        if (f.required && !kept) return { ok: false, field: f.key }
        continue
      }
      if (f.key === "uri" && !/^https?:\/\/[^/\s]+/.test(v)) return { ok: false, field: f.key }
      config[f.key] = v
    }
  }
  const body: SaveSecretManagerRequest = { desc: form.desc.trim(), config }
  if (form.clear.length > 0) body.clear = form.clear
  return { ok: true, type: form.type, name, body }
}

/** How a policy or a certificate references a secret of this manager. */
export function referenceExample(type: ManagerType, name: string): string {
  const what = type === "vault" ? "<path>" : "<secret-name>"
  return `$secret://${type}/${name}/${what}/<field>`
}
