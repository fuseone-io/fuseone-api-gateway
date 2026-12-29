// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react"
import { describe, expect, it } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import { NextIntlClientProvider } from "next-intl"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import { WebhookDeliveryFields } from "@/components/events/webhook-delivery-fields"
import { rowsToHeaders, type HeaderRow } from "@/lib/webhook-form"

function Form({ onChange }: { onChange: (rows: HeaderRow[]) => void }) {
  const [headers, setHeaders] = useState<HeaderRow[]>([{ name: "X-Team", value: "billing" }])
  const [attempts, setAttempts] = useState("4")
  const [backoff, setBackoff] = useState("10, 30, 90")
  const [ordered, setOrdered] = useState(false)
  return (
    <WebhookDeliveryFields
      headers={headers} onHeadersChange={(rows) => {
        setHeaders(rows)
        onChange(rows)
      }}
      attempts={attempts} onAttemptsChange={setAttempts}
      backoff={backoff} onBackoffChange={setBackoff}
      ordered={ordered} onOrderedChange={setOrdered}
    />
  )
}

describe("webhook delivery fields", () => {
  it("adds, edits and removes headers", () => {
    let latest: HeaderRow[] = []
    render(
      <NextIntlClientProvider locale="en" timeZone="UTC" messages={en}>
        <Form onChange={(rows) => { latest = rows }} />
      </NextIntlClientProvider>,
    )
    fireEvent.click(screen.getByText("Add header"))
    const names = screen.getAllByLabelText("Name")
    const values = screen.getAllByLabelText("Value")
    fireEvent.change(names[1], { target: { value: "Authorization" } })
    fireEvent.change(values[1], { target: { value: "Bearer t" } })
    expect(rowsToHeaders(latest)).toEqual({ headers: { "X-Team": "billing", Authorization: "Bearer t" } })

    fireEvent.click(screen.getAllByLabelText("Remove header")[0])
    expect(rowsToHeaders(latest)).toEqual({ headers: { Authorization: "Bearer t" } })
    expect(screen.getByLabelText("Ordered delivery")).toBeTruthy()
  })

  it("has every message in both languages", () => {
    const keys = (o: object) => Object.keys(o).sort()
    expect(keys(ptBR.eventApis.webhookForm)).toEqual(keys(en.eventApis.webhookForm))
  })
})
