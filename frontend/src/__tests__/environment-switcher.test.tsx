// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { StrictMode } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { render } from "@testing-library/react"

vi.mock("@/lib/api-client", () => ({ api: { listEnvironments: vi.fn() } }))
vi.mock("sonner", () => ({ toast: { error: vi.fn() } }))

import { api } from "@/lib/api-client"
import { toast } from "sonner"
import { EnvironmentChangedError } from "@/lib/active-environment"
import { useEnvironmentStore } from "@/stores/environment-store"
import { EnvironmentSwitcher } from "@/components/environment-switcher"
import type { Environment } from "@/types/environment"

const env = (id: string, is_default = false) => ({ id, name: id, is_default }) as unknown as Environment
const settled = () => new Promise((r) => setTimeout(r, 0))

describe("reading the environments", () => {
  const unhandled = vi.fn()
  beforeEach(() => {
    vi.mocked(api.listEnvironments).mockReset()
    vi.mocked(toast.error).mockReset()
    unhandled.mockReset()
    process.on("unhandledRejection", unhandled)
    useEnvironmentStore.setState({ environments: [], loading: false })
  })
  afterEach(() => {
    process.off("unhandledRejection", unhandled)
  })

  it("a read cancelled by the switch to the default is not a failure", async () => {
    vi.mocked(api.listEnvironments).mockRejectedValue(new EnvironmentChangedError())
    await expect(useEnvironmentStore.getState().fetchEnvironments()).resolves.toBeUndefined()
    expect(useEnvironmentStore.getState().loading).toBe(false)
  })

  it("an answer that a newer read replaced does not overwrite it", async () => {
    let first!: (v: Environment[]) => void
    vi.mocked(api.listEnvironments)
      .mockReturnValueOnce(new Promise((r) => (first = r)))
      .mockResolvedValueOnce([env("b", true), env("c")])
    const a = useEnvironmentStore.getState().fetchEnvironments()
    await useEnvironmentStore.getState().fetchEnvironments()
    first([env("old", true)])
    await a
    expect(useEnvironmentStore.getState().environments.map((e) => e.id)).toEqual(["b", "c"])
  })

  it("a read that a newer one replaced does not fail either", async () => {
    let first!: (e: Error) => void
    vi.mocked(api.listEnvironments)
      .mockReturnValueOnce(new Promise((_, reject) => (first = reject)))
      .mockResolvedValueOnce([env("b", true)])
    const a = useEnvironmentStore.getState().fetchEnvironments()
    await useEnvironmentStore.getState().fetchEnvironments()
    first(new SyntaxError("Unexpected end of JSON input"))
    await expect(a).resolves.toBeUndefined()
  })

  it("the switcher shows a failure and leaves no rejection unhandled", async () => {
    vi.mocked(api.listEnvironments)
      .mockRejectedValueOnce(new EnvironmentChangedError())
      .mockRejectedValue(new Error("Failed to fetch"))
    render(
      <StrictMode>
        <EnvironmentSwitcher />
      </StrictMode>,
    )
    await settled()
    await settled()
    expect(unhandled).not.toHaveBeenCalled()
    expect(toast.error).toHaveBeenCalledWith("Failed to fetch")
    expect(toast.error).not.toHaveBeenCalledWith(new EnvironmentChangedError().message)
  })
})
