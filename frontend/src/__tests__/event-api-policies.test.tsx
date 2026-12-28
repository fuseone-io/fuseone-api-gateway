// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react"
import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, within } from "@testing-library/react"
import { NextIntlClientProvider } from "next-intl"

import messages from "@/i18n/messages/en.json"
import { EventApiPolicies } from "@/components/events/event-api-policies"
import {
  EVENT_API_EXCLUDED_PLUGINS,
  parsePolicyConfig,
  samePolicies,
  toPolicies,
  withPolicy,
  withoutPolicy,
  type Policies,
} from "@/lib/event-api-policies"

vi.mock("@/components/flow/policy-gallery", () => ({
  PolicyGallery: ({ onAddPolicy, excludePlugins }: { onAddPolicy: (n: string) => void; excludePlugins: string[] }) => (
    <div data-testid="gallery" data-excluded={excludePlugins.join(",")}>
      <button onClick={() => onAddPolicy("custom-plugin")}>pick custom-plugin</button>
    </div>
  ),
}))

describe("event API policies", () => {
  it("read the stored plugins, keeping only configurations that are objects", () => {
    expect(toPolicies({ "key-auth": { hide_credentials: true }, broken: 1, other: null, list: [] })).toEqual({
      "key-auth": { hide_credentials: true },
    })
    expect(toPolicies(undefined)).toEqual({})
    expect(toPolicies(null)).toEqual({})
  })

  it("add, replace and remove a policy without touching the others", () => {
    const start: Policies = { "key-auth": {} }
    const added = withPolicy(start, "limit-count", { count: 10 })
    expect(added).toEqual({ "key-auth": {}, "limit-count": { count: 10 } })
    expect(start).toEqual({ "key-auth": {} })
    expect(withPolicy(added, "limit-count", { count: 20 })["limit-count"]).toEqual({ count: 20 })
    expect(withoutPolicy(added, "key-auth")).toEqual({ "limit-count": { count: 10 } })
    expect(added["key-auth"]).toEqual({})
  })

  it("take a JSON configuration only as an object", () => {
    expect(parsePolicyConfig('{"count": 5}')).toEqual({ config: { count: 5 } })
    expect(parsePolicyConfig("  ")).toEqual({ config: {} })
    expect(parsePolicyConfig("{")).toEqual({ error: "invalidJson" })
    for (const text of ["[]", "1", '"x"', "null"]) {
      expect(parsePolicyConfig(text), text).toEqual({ error: "notObject" })
    }
  })

  it("compare policies as values, whatever the order of the keys", () => {
    expect(samePolicies({ a: { x: 1, y: [1, 2] }, b: {} }, { b: {}, a: { y: [1, 2], x: 1 } })).toBe(true)
    expect(samePolicies({ a: { x: 1 } }, { a: { x: 2 } })).toBe(false)
    expect(samePolicies({ a: {} }, { a: {}, b: {} })).toBe(false)
    expect(samePolicies({ a: { y: [1, 2] } }, { a: { y: [2, 1] } })).toBe(false)
  })

  it("leave out the plugins the routes set or that replace the Event Gateway", () => {
    expect(EVENT_API_EXCLUDED_PLUGINS).toContain("proxy-rewrite")
    expect(EVENT_API_EXCLUDED_PLUGINS).toContain("traffic-split")
  })
})

function Harness({ initial, onChange }: { initial: Policies; onChange?: (p: Policies) => void }) {
  const [value, setValue] = useState(initial)
  return (
    <NextIntlClientProvider locale="en" timeZone="UTC" messages={messages}>
      <EventApiPolicies
        value={value}
        onChange={(p) => {
          setValue(p)
          onChange?.(p)
        }}
      />
    </NextIntlClientProvider>
  )
}

describe("EventApiPolicies", () => {
  it("lists the policies and removes one", () => {
    const onChange = vi.fn()
    render(<Harness initial={{ "key-auth": { hide_credentials: true }, "custom-plugin": {} }} onChange={onChange} />)
    expect(screen.getByText("custom-plugin")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Remove custom-plugin" }))
    expect(onChange).toHaveBeenLastCalledWith({ "key-auth": { hide_credentials: true } })
    expect(screen.queryByText("custom-plugin")).toBeNull()
  })

  it("says when there is none", () => {
    render(<Harness initial={{}} />)
    expect(screen.getByText(messages.eventApis.policies.empty)).toBeTruthy()
  })

  it("adds a policy from the gallery, configured as JSON when it has no form", () => {
    const onChange = vi.fn()
    render(<Harness initial={{}} onChange={onChange} />)
    fireEvent.click(screen.getByRole("button", { name: messages.eventApis.policies.add }))
    const gallery = screen.getByTestId("gallery")
    expect(gallery.dataset.excluded?.split(",")).toEqual([...EVENT_API_EXCLUDED_PLUGINS])
    fireEvent.click(within(gallery).getByText("pick custom-plugin"))

    const dialog = screen.getByRole("dialog")
    const json = within(dialog).getByRole("textbox")
    fireEvent.change(json, { target: { value: "[1]" } })
    fireEvent.click(within(dialog).getByRole("button", { name: messages.eventApis.policies.apply }))
    expect(within(screen.getByRole("dialog")).getByText(messages.eventApis.policies.notObject)).toBeTruthy()
    expect(onChange).not.toHaveBeenCalled()

    fireEvent.change(json, { target: { value: '{"level": 2}' } })
    fireEvent.click(within(dialog).getByRole("button", { name: messages.eventApis.policies.apply }))
    expect(onChange).toHaveBeenLastCalledWith({ "custom-plugin": { level: 2 } })
  })

  it("edits a policy's configuration", () => {
    const onChange = vi.fn()
    render(<Harness initial={{ "custom-plugin": { level: 1 } }} onChange={onChange} />)
    fireEvent.click(screen.getByRole("button", { name: "Edit custom-plugin" }))
    const dialog = screen.getByRole("dialog")
    const json = within(dialog).getByRole("textbox") as HTMLTextAreaElement
    expect(JSON.parse(json.value)).toEqual({ level: 1 })
    fireEvent.change(json, { target: { value: "{" } })
    fireEvent.click(within(dialog).getByRole("button", { name: messages.eventApis.policies.apply }))
    expect(within(screen.getByRole("dialog")).getByText(messages.eventApis.policies.invalidJson)).toBeTruthy()
    fireEvent.change(json, { target: { value: '{"level": 3}' } })
    fireEvent.click(within(dialog).getByRole("button", { name: messages.eventApis.policies.apply }))
    expect(onChange).toHaveBeenLastCalledWith({ "custom-plugin": { level: 3 } })
  })
})
