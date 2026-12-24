// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { PluginFormRenderer } from "@/components/flow/plugin-form-renderer"
import type { PluginFormDef } from "@/lib/plugin-forms"

const form: PluginFormDef = {
  pluginName: "http-callout",
  groups: [{ title: "Callout", fields: [{ key: "variables", label: "Variables (JSON)", type: "json" }] }],
}

afterEach(cleanup)

it("shows the stored value as JSON and saves what parses", () => {
  const onChange = vi.fn()
  const vars = [{ name: "risk", source: "$.score" }]
  render(<PluginFormRenderer formDef={form} config={{ variables: vars }} onChange={onChange} readOnly={false} />)
  const box = screen.getByRole("textbox") as HTMLTextAreaElement
  expect(JSON.parse(box.value)).toEqual(vars)

  // while it does not parse, nothing is saved and the field says why
  fireEvent.change(box, { target: { value: '[{"name": "risk",' } })
  expect(onChange).not.toHaveBeenCalled()
  expect(screen.getByText(/invalid json/i)).toBeTruthy()
  expect(box.value).toBe('[{"name": "risk",')

  fireEvent.change(box, { target: { value: '[{"name": "code", "source": "$.code"}]' } })
  expect(onChange).toHaveBeenLastCalledWith({ variables: [{ name: "code", source: "$.code" }] })
  expect(screen.queryByText(/invalid json/i)).toBeNull()
})

it("unsets the field when emptied", () => {
  const onChange = vi.fn()
  render(<PluginFormRenderer formDef={form} config={{ variables: [] }} onChange={onChange} readOnly={false} />)
  fireEvent.change(screen.getByRole("textbox"), { target: { value: "" } })
  const saved = onChange.mock.lastCall?.[0] as Record<string, unknown>
  expect(saved.variables).toBeUndefined()
})
