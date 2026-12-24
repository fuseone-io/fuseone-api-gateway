// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { PluginFormRenderer } from "@/components/flow/plugin-form-renderer"
import { PLUGIN_FORM_REGISTRY, type PluginFormDef } from "@/lib/plugin-forms"

afterEach(cleanup)

it("shows what the gateway assumes without saving it", () => {
  const onChange = vi.fn()
  render(
    <PluginFormRenderer formDef={PLUGIN_FORM_REGISTRY["hmac-signature"]} config={{}} onChange={onChange} readOnly={false} />,
  )
  // Plain is the sender when none is set: its own settings are shown
  expect(screen.getByText("Algorithm")).toBeTruthy()
  expect(screen.getByText("Prefix")).toBeTruthy()
  expect(onChange).not.toHaveBeenCalled()
})

it("saves the form's cleanup of an edit, not the bare edit", () => {
  const onChange = vi.fn()
  const form: PluginFormDef = {
    pluginName: "t",
    groups: [{ title: "T", fields: [{ key: "name", label: "Name", type: "string" }] }],
    afterEdit: (next, key) => {
      if (key === "name") delete next.stale
      return next
    },
  }
  const config = { name: "a", stale: 1 }
  render(<PluginFormRenderer formDef={form} config={config} onChange={onChange} readOnly={false} />)
  fireEvent.change(screen.getByRole("textbox"), { target: { value: "b" } })
  expect(onChange).toHaveBeenLastCalledWith({ name: "b" })
  // the configuration it was given is left as it was
  expect(config).toEqual({ name: "a", stale: 1 })
})
