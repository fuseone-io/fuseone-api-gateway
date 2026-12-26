// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import CompositionEditor from "@/components/editors/composition-editor"

afterEach(cleanup)

function editor(config: Record<string, unknown>, readOnly = false) {
  const onChange = vi.fn()
  render(
    <CompositionEditor
      config={config}
      onChange={onChange}
      readOnly={readOnly}
      policyName="api-composition"
    />
  )
  return onChange
}

describe("API Composition TLS", () => {
  it("preserves an explicit opt-out when editing an unrelated field", () => {
    const onChange = editor({ ssl_verify: false })
    fireEvent.click(screen.getByRole("button", { name: "Parallel" }))
    expect(onChange).toHaveBeenCalledWith(
      expect.objectContaining({ execution: "parallel", ssl_verify: false })
    )
  })

  it("verifies by default and keeps the setting across subsequent edits", () => {
    const onChange = editor({})
    const toggle = screen.getByRole("switch", { name: "Verify TLS" })
    expect(toggle).toBeChecked()
    expect(onChange).not.toHaveBeenCalled()
    fireEvent.click(toggle)
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ ssl_verify: false }))
    expect(screen.getByText(/all HTTPS steps/i)).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "Parallel" }))
    expect(onChange).toHaveBeenLastCalledWith(
      expect.objectContaining({ execution: "parallel", ssl_verify: false })
    )
    fireEvent.click(toggle)
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ ssl_verify: true }))
  })

  it("shows a saved opt-out in read-only mode without editing it", () => {
    const onChange = editor({ ssl_verify: false }, true)
    const toggle = screen.getByRole("switch", { name: "Verify TLS" })
    expect(toggle).not.toBeChecked()
    expect(toggle).toBeDisabled()
    fireEvent.click(toggle)
    expect(onChange).not.toHaveBeenCalled()
  })
})
