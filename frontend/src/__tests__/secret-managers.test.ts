// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { managerRequest, referenceExample, emptyManagerForm, formFromManager } from "@/lib/secret-managers"
import type { GatewaySecretManager } from "@/types/api"

vi.mock("@/lib/api-client", () => ({
  api: {
    listSecretManagers: vi.fn(),
    saveSecretManager: vi.fn(),
    createSecretManager: vi.fn(),
    deleteSecretManager: vi.fn(),
  },
}))

import { api } from "@/lib/api-client"
import { useSecretManagerStore } from "@/stores/secret-manager-store"

describe("managerRequest", () => {
  it("builds a Vault manager", () => {
    const form = {
      ...emptyManagerForm(),
      name: "prod",
      desc: "Production",
      fields: { uri: "https://vault.example.com", prefix: "kv/apisix", token: "hvs.x", namespace: "" },
    }
    expect(managerRequest(form)).toEqual({
      ok: true,
      type: "vault",
      name: "prod",
      body: {
        desc: "Production",
        config: { uri: "https://vault.example.com", prefix: "kv/apisix", token: "hvs.x" },
      },
    })
  })

  it("reads a GCP service account file", () => {
    const sa = JSON.stringify({
      type: "service_account",
      project_id: "p",
      client_email: "sa@p.iam.gserviceaccount.com",
      private_key: "-----BEGIN PRIVATE KEY-----\nX",
      token_uri: "https://oauth2.googleapis.com/token",
    })
    const r = managerRequest({ ...emptyManagerForm(), type: "gcp", name: "main", serviceAccount: sa })
    expect(r).toEqual({
      ok: true,
      type: "gcp",
      name: "main",
      body: {
        desc: "",
        config: {
          auth_config: {
            project_id: "p",
            client_email: "sa@p.iam.gserviceaccount.com",
            private_key: "-----BEGIN PRIVATE KEY-----\nX",
            token_uri: "https://oauth2.googleapis.com/token",
          },
        },
      },
    })
  })

  it("leaves stored credentials alone on an edit", () => {
    const stored: GatewaySecretManager = {
      id: "gcp/main",
      type: "gcp",
      name: "main",
      config: { auth_config: { client_email: "sa@p", project_id: "p" } },
      secrets_set: ["auth_config.private_key"],
    }
    const r = managerRequest(formFromManager(stored))
    expect(r).toEqual({
      ok: true,
      type: "gcp",
      name: "main",
      body: { desc: "", config: { auth_config: { client_email: "sa@p", project_id: "p" } } },
    })
    const vault: GatewaySecretManager = {
      id: "vault/prod",
      type: "vault",
      name: "prod",
      config: { uri: "https://v", prefix: "kv" },
      secrets_set: ["token"],
    }
    expect(managerRequest(formFromManager(vault))).toMatchObject({
      ok: true,
      body: { config: { uri: "https://v", prefix: "kv" } },
    })
  })

  it("reports invalid fields", () => {
    const bad = (patch: Partial<ReturnType<typeof emptyManagerForm>>) =>
      managerRequest({ ...emptyManagerForm(), name: "n", ...patch })
    expect(bad({ name: "" })).toEqual({ ok: false, field: "name" })
    expect(bad({ name: "with space" })).toEqual({ ok: false, field: "name" })
    expect(bad({ fields: { uri: "ftp://x", prefix: "p", token: "t" } })).toEqual({ ok: false, field: "uri" })
    expect(bad({ fields: { uri: "https://x", prefix: "", token: "t" } })).toEqual({ ok: false, field: "prefix" })
    expect(bad({ fields: { uri: "https://x", prefix: "p", token: "" } })).toEqual({ ok: false, field: "token" })
    expect(bad({ type: "aws", fields: { region: "" } })).toEqual({ ok: false, field: "region" })
    expect(bad({ type: "gcp", serviceAccount: "{" })).toEqual({ ok: false, field: "serviceAccount" })
    expect(bad({ type: "gcp", serviceAccount: '{"project_id":"p"}' })).toEqual({
      ok: false,
      field: "serviceAccount",
    })
  })
})

describe("a GCP manager's credential source", () => {
  const sa = JSON.stringify({ client_email: "sa@p", private_key: "-----BEGIN PRIVATE KEY-----\nX", project_id: "p" })
  const carried: GatewaySecretManager = {
    id: "gcp/main",
    type: "gcp",
    name: "main",
    config: { auth_config: { client_email: "sa@p", project_id: "p" }, ssl_verify: false },
    secrets_set: ["auth_config.private_key"],
  }
  const fromFile: GatewaySecretManager = {
    id: "gcp/file",
    type: "gcp",
    name: "file",
    config: { auth_file: "/etc/gcp.json", ssl_verify: false },
    secrets_set: [],
  }

  it("is read from the stored manager", () => {
    expect(formFromManager(carried)).toMatchObject({ gcpSource: "account", authFile: "" })
    const form = formFromManager(fromFile)
    expect(form).toMatchObject({ gcpSource: "file", authFile: "/etc/gcp.json" })
    expect(form.extra).not.toHaveProperty("auth_file")
    expect(emptyManagerForm()).toMatchObject({ gcpSource: "account", authFile: "" })
  })

  it("moves a manager to a key file on the gateway", () => {
    const form = { ...formFromManager(carried), gcpSource: "file" as const, authFile: " /etc/sa.json " }
    expect(managerRequest(form)).toEqual({
      ok: true,
      type: "gcp",
      name: "main",
      body: { desc: "", config: { auth_file: "/etc/sa.json", ssl_verify: false } },
    })
    expect(managerRequest({ ...form, authFile: " " })).toEqual({ ok: false, field: "authFile" })
  })

  it("moves a manager from a key file to a service account", () => {
    const form = { ...formFromManager(fromFile), gcpSource: "account" as const }
    // there is no stored key to keep: the service account is needed
    expect(managerRequest(form)).toEqual({ ok: false, field: "serviceAccount" })
    const r = managerRequest({ ...form, serviceAccount: sa })
    expect(r).toMatchObject({ ok: true, body: { config: { ssl_verify: false, auth_config: { client_email: "sa@p" } } } })
    expect(r.ok && r.body.config).not.toHaveProperty("auth_file")
  })
})

describe("referenceExample", () => {
  it("shows how plugins reference a secret", () => {
    expect(referenceExample("vault", "prod")).toBe("$secret://vault/prod/<path>/<field>")
    expect(referenceExample("aws", "main")).toBe("$secret://aws/main/<secret-name>/<field>")
  })
})

describe("useSecretManagerStore", () => {
  beforeEach(() => {
    useSecretManagerStore.setState({ managers: [], loading: false })
    vi.mocked(api.listSecretManagers).mockReset()
    vi.mocked(api.saveSecretManager).mockReset()
    vi.mocked(api.createSecretManager).mockReset()
    vi.mocked(api.deleteSecretManager).mockReset()
  })

  it("creates a manager with a request that never replaces one", async () => {
    const dev: GatewaySecretManager = { id: "vault/dev", type: "vault", name: "dev", config: {}, secrets_set: [] }
    vi.mocked(api.createSecretManager).mockResolvedValue(dev)
    await useSecretManagerStore.getState().createManager("vault", "dev", { desc: "", config: {} })
    expect(api.createSecretManager).toHaveBeenCalledWith("vault", "dev", { desc: "", config: {} })
    expect(api.saveSecretManager).not.toHaveBeenCalled()
    expect(useSecretManagerStore.getState().managers).toEqual([dev])
  })

  it("fetches, saves and deletes managers", async () => {
    const prod: GatewaySecretManager = { id: "vault/prod", type: "vault", name: "prod", config: {}, secrets_set: [] }
    vi.mocked(api.listSecretManagers).mockResolvedValue([prod])
    await useSecretManagerStore.getState().fetchManagers()
    expect(useSecretManagerStore.getState().managers).toEqual([prod])

    const main: GatewaySecretManager = { id: "aws/main", type: "aws", name: "main", config: {}, secrets_set: [] }
    vi.mocked(api.saveSecretManager).mockResolvedValue(main)
    await useSecretManagerStore.getState().saveManager("aws", "main", { desc: "", config: {} })
    expect(useSecretManagerStore.getState().managers.map((m) => m.id)).toEqual(["aws/main", "vault/prod"])

    vi.mocked(api.deleteSecretManager).mockResolvedValue(undefined)
    await useSecretManagerStore.getState().deleteManager("vault", "prod")
    expect(api.deleteSecretManager).toHaveBeenCalledWith("vault", "prod")
    expect(useSecretManagerStore.getState().managers.map((m) => m.id)).toEqual(["aws/main"])
  })
})

describe("editing a manager", () => {
  it("keeps the settings the form does not show", () => {
    const gcp: GatewaySecretManager = {
      id: "gcp/main",
      type: "gcp",
      name: "main",
      config: { auth_config: { client_email: "sa@p", project_id: "p" }, ssl_verify: false },
      secrets_set: ["auth_config.private_key"],
    }
    expect(managerRequest({ ...formFromManager(gcp), desc: "Main" })).toEqual({
      ok: true,
      type: "gcp",
      name: "main",
      body: {
        desc: "Main",
        config: { auth_config: { client_email: "sa@p", project_id: "p" }, ssl_verify: false },
      },
    })
    const vault: GatewaySecretManager = {
      id: "vault/prod",
      type: "vault",
      name: "prod",
      config: { uri: "https://v", prefix: "kv", timeout: 5, retry: { max: 2 } },
      secrets_set: ["token"],
    }
    expect(managerRequest(formFromManager(vault))).toMatchObject({
      ok: true,
      body: { config: { uri: "https://v", prefix: "kv", timeout: 5, retry: { max: 2 } } },
    })
  })

  it("keeps a GCP manager that reads its key from a file", () => {
    const gcp: GatewaySecretManager = {
      id: "gcp/file",
      type: "gcp",
      name: "file",
      config: { auth_file: "/etc/gcp.json" },
      secrets_set: [],
    }
    expect(managerRequest({ ...formFromManager(gcp), desc: "x" })).toMatchObject({
      ok: true,
      body: { desc: "x", config: { auth_file: "/etc/gcp.json" } },
    })
  })

  it("removes an optional credential when asked", () => {
    const aws: GatewaySecretManager = {
      id: "aws/prod",
      type: "aws",
      name: "prod",
      config: { region: "us-east-1", access_key_id: "AKIA1" },
      secrets_set: ["secret_access_key", "session_token"],
    }
    const form = { ...formFromManager(aws), clear: ["session_token"] }
    expect(managerRequest(form)).toMatchObject({
      ok: true,
      body: { config: { region: "us-east-1", access_key_id: "AKIA1" }, clear: ["session_token"] },
    })
    // nothing to clear: no "clear"
    const r = managerRequest(formFromManager(aws))
    expect(r.ok && "clear" in r.body).toBe(false)
  })
})

describe("manager types", () => {
  it("offers only the types the form can edit", async () => {
    const { MANAGER_TYPE_LABELS, MANAGER_FIELDS } = await import("@/lib/secret-managers")
    expect(Object.keys(MANAGER_TYPE_LABELS).sort()).toEqual(Object.keys(MANAGER_FIELDS).sort())
  })
})

describe("workload identity", () => {
  it("builds managers that carry no credentials", () => {
    const vault = managerRequest({
      ...emptyManagerForm(),
      auth: "workload",
      name: "k8s",
      fields: { uri: "https://vault.example.com", prefix: "kv", role: "gw", auth_mount: "", token: "left over" },
    })
    expect(vault).toEqual({
      ok: true,
      type: "vault",
      name: "k8s",
      body: {
        desc: "",
        config: { auth_method: "workload_identity", uri: "https://vault.example.com", prefix: "kv", role: "gw" },
      },
    })
    const aws = managerRequest({
      ...emptyManagerForm(),
      type: "aws",
      auth: "workload",
      name: "irsa",
      fields: { region: "us-east-1", role_arn: "arn:aws:iam::1:role/r" },
    })
    expect(aws).toMatchObject({
      ok: true,
      body: { config: { auth_method: "workload_identity", region: "us-east-1", role_arn: "arn:aws:iam::1:role/r" } },
    })
    const gcp = managerRequest({ ...emptyManagerForm(), type: "gcp", auth: "workload", name: "gke", serviceAccount: "{}" })
    expect(gcp).toEqual({
      ok: true,
      type: "gcp",
      name: "gke",
      body: { desc: "", config: { auth_method: "workload_identity" } },
    })
  })

  it("needs a Vault role", () => {
    const r = managerRequest({
      ...emptyManagerForm(),
      auth: "workload",
      name: "k8s",
      fields: { uri: "https://v", prefix: "kv" },
    })
    expect(r).toEqual({ ok: false, field: "role" })
  })

  it("reads the method back, and switching drops what the other method used", () => {
    const wi: GatewaySecretManager = {
      id: "aws/irsa",
      type: "aws",
      name: "irsa",
      config: { auth_method: "workload_identity", region: "us-east-1", role_arn: "arn:r", timeout: 3 },
      secrets_set: [],
    }
    const form = formFromManager(wi)
    expect(form.auth).toBe("workload")
    expect(form.fields.role_arn).toBe("arn:r")
    // to credentials: they are needed, and the method goes
    expect(managerRequest({ ...form, auth: "static" })).toEqual({ ok: false, field: "access_key_id" })
    const r = managerRequest({ ...form, auth: "static", fields: { ...form.fields, access_key_id: "AK", secret_access_key: "S" } })
    expect(r.ok && r.body.config).toEqual({ region: "us-east-1", access_key_id: "AK", secret_access_key: "S", timeout: 3 })

    const gcp: GatewaySecretManager = {
      id: "gcp/main",
      type: "gcp",
      name: "main",
      config: { auth_config: { client_email: "sa@p", project_id: "p" }, ssl_verify: false },
      secrets_set: ["auth_config.private_key"],
    }
    const moved = managerRequest({ ...formFromManager(gcp), auth: "workload" })
    expect(moved.ok && moved.body.config).toEqual({ auth_method: "workload_identity", ssl_verify: false })
  })
})
