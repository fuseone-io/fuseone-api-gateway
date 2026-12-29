// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useTranslations } from "next-intl"
import { Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import type { HeaderRow } from "@/lib/webhook-form"

interface Props {
  headers: HeaderRow[]
  onHeadersChange: (rows: HeaderRow[]) => void
  attempts: string
  onAttemptsChange: (v: string) => void
  backoff: string
  onBackoffChange: (v: string) => void
  ordered: boolean
  onOrderedChange: (v: boolean) => void
}

// The webhook dialog's delivery settings: the headers sent with each
// delivery, the retry policy and the ordering.
export function WebhookDeliveryFields(p: Props) {
  const t = useTranslations("eventApis.webhookForm")
  const setRow = (i: number, row: Partial<HeaderRow>) =>
    p.onHeadersChange(p.headers.map((r, j) => (j === i ? { ...r, ...row } : r)))

  return (
    <>
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <Label>{t("headers")}</Label>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => p.onHeadersChange([...p.headers, { name: "", value: "" }])}
          >
            <Plus className="mr-1 h-3 w-3" />
            {t("addHeader")}
          </Button>
        </div>
        {p.headers.map((row, i) => (
          <div key={i} className="flex gap-2">
            <Input
              aria-label={t("headerName")}
              placeholder={t("headerName")}
              value={row.name}
              onChange={(e) => setRow(i, { name: e.target.value })}
              className="font-mono text-xs"
            />
            <Input
              aria-label={t("headerValue")}
              placeholder={t("headerValue")}
              value={row.value}
              onChange={(e) => setRow(i, { value: e.target.value })}
              className="font-mono text-xs"
            />
            <Button
              type="button"
              variant="ghost"
              size="icon"
              aria-label={t("removeHeader")}
              onClick={() => p.onHeadersChange(p.headers.filter((_, j) => j !== i))}
            >
              <Trash2 className="h-4 w-4" />
            </Button>
          </div>
        ))}
        <p className="text-xs text-muted-foreground">{t("headersHelp")}</p>
      </div>
      <div className="grid grid-cols-2 gap-3">
        <div className="space-y-2">
          <Label htmlFor="wh-attempts">{t("maxAttempts")}</Label>
          <Input
            id="wh-attempts"
            type="number"
            min={1}
            max={20}
            value={p.attempts}
            onChange={(e) => p.onAttemptsChange(e.target.value)}
          />
        </div>
        <div className="space-y-2">
          <Label htmlFor="wh-backoff">{t("backoff")}</Label>
          <Input
            id="wh-backoff"
            value={p.backoff}
            onChange={(e) => p.onBackoffChange(e.target.value)}
            placeholder="10, 30, 90"
            className="font-mono text-xs"
          />
        </div>
      </div>
      <p className="text-xs text-muted-foreground">{t("retryHelp")}</p>
      <div className="flex items-center justify-between gap-4">
        <div>
          <Label htmlFor="wh-ordered">{t("ordered")}</Label>
          <p className="text-xs text-muted-foreground">{t("orderedHelp")}</p>
        </div>
        <Switch id="wh-ordered" checked={p.ordered} onCheckedChange={p.onOrderedChange} />
      </div>
    </>
  )
}
