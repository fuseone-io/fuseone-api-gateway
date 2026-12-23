// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("@/lib/api-client", () => ({
  api: {
    listSecrets: vi.fn(),
    listSecretManagers: vi.fn(),
    saveSecretManager: vi.fn(),
    deleteSecretManager: vi.fn(),
  },
}))

import { api } from "@/lib/api-client"
import { useSecretManagerStore } from "@/stores/secret-manager-store"
import { SecretSelector } from "@/components/flow/secret-selector"
import type { GatewaySecretManager } from "@/types/api"

const manager = (type: "vault" | "aws", name: string): GatewaySecretManager => ({
  id: `${type}/${name}`,
  type,
  name,
  config: {},
  secrets_set: [],
})

const open = () => fireEvent.click(screen.getByText("Select a secret reference..."))

beforeEach(() => {
  vi.mocked(api.listSecrets).mockReset()
  vi.mocked(api.listSecretManagers).mockReset()
  useSecretManagerStore.setState({ managers: [], loading: false, loaded: false })
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver
})

describe("SecretSelector", () => {
  it("says when it could not read, and reads again", async () => {
    vi.mocked(api.listSecrets).mockRejectedValueOnce(new Error("down"))
    vi.mocked(api.listSecretManagers).mockResolvedValue([])
    render(<SecretSelector value="" onChange={() => {}} readOnly={false} />)
    open()
    expect(await screen.findByText("Could not load the secrets.")).toBeInTheDocument()
    expect(screen.queryByText("No secrets or managers configured")).not.toBeInTheDocument()

    vi.mocked(api.listSecrets).mockResolvedValueOnce({
      data: [{ id: "1", name: "db-password" }],
    } as never)
    fireEvent.click(screen.getByText("Retry"))
    expect(await screen.findByText("db-password")).toBeInTheDocument()
  })

  it("shows the managers of the store, as they change", async () => {
    vi.mocked(api.listSecrets).mockResolvedValue({ data: [] } as never)
    vi.mocked(api.listSecretManagers).mockResolvedValue([manager("vault", "prod")])
    render(<SecretSelector value="" onChange={() => {}} readOnly={false} />)
    open()
    expect(await screen.findByText("prod")).toBeInTheDocument()
    // a manager added on the Secrets page shows without reloading
    useSecretManagerStore.setState((s) => ({ managers: [...s.managers, manager("aws", "main")] }))
    expect(await screen.findByText("main")).toBeInTheDocument()
  })

  it("keeps the path typed for each manager apart", async () => {
    vi.mocked(api.listSecrets).mockResolvedValue({ data: [] } as never)
    vi.mocked(api.listSecretManagers).mockResolvedValue([manager("vault", "a"), manager("aws", "b")])
    const onChange = vi.fn()
    render(<SecretSelector value="" onChange={onChange} readOnly={false} />)
    open()
    await waitFor(() => expect(screen.getAllByPlaceholderText("secret/path/key")).toHaveLength(2))
    // by id: aws/b, then vault/a
    const [first, second] = screen.getAllByPlaceholderText("secret/path/key")
    fireEvent.change(first, { target: { value: "kv/db" } })
    expect((second as HTMLInputElement).value).toBe("")
    fireEvent.keyDown(first, { key: "Enter" })
    expect(onChange).toHaveBeenCalledWith("$secret://aws/b/kv/db")
  })
})
