// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { planErrorText } from "@/lib/plan-errors"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { usePlansStore } from "@/stores/plans-store"
import type { Plan } from "@/types/plans"

// How a plan shows in the developer portal: its name, description and
// characteristics. Its security and rules are not edited here.
function PlanOffer({ plan }: { plan: Plan }) {
  const t = useTranslations("apiPlans")
  const saveOffer = usePlansStore((s) => s.saveOffer)
  const [name, setName] = useState(plan.name)
  const [description, setDescription] = useState(plan.description)
  const [characteristics, setCharacteristics] = useState(plan.characteristics.join("\n"))
  const [saving, setSaving] = useState(false)
  const id = `offer-${plan.id}`

  const save = async () => {
    setSaving(true)
    try {
      await saveOffer(plan.id, {
        name: name.trim(),
        description,
        characteristics: characteristics.split("\n").map((c) => c.trim()).filter(Boolean),
      })
      toast.success(t("offer.saved"))
    } catch (err) {
      toast.error(planErrorText(err, t))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <span className="font-mono text-xs text-muted-foreground">{plan.slug}</span>
          <Badge variant="outline">{t(`plans.statuses.${plan.status}`)}</Badge>
        </CardTitle>
        <CardDescription>{t("offer.description")}</CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <div className="space-y-1.5">
          <Label htmlFor={`${id}-name`}>{t("offer.name")}</Label>
          <Input id={`${id}-name`} value={name} onChange={(e) => setName(e.target.value)} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor={`${id}-description`}>{t("offer.text")}</Label>
          <Textarea id={`${id}-description`} value={description} onChange={(e) => setDescription(e.target.value)} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor={`${id}-characteristics`}>{t("offer.characteristics")}</Label>
          <Textarea
            id={`${id}-characteristics`}
            value={characteristics}
            onChange={(e) => setCharacteristics(e.target.value)}
          />
          <p className="text-xs text-muted-foreground">{t("offer.characteristicsHelp")}</p>
        </div>
        <div className="flex justify-end">
          <Button size="sm" onClick={save} disabled={saving || name.trim() === "" || plan.status === "closed"}>
            {t("offer.save")}
          </Button>
        </div>
      </CardContent>
    </Card>
  )
}

export function OfferEditor() {
  const t = useTranslations("apiPlans")
  const plans = usePlansStore((s) => s.plans)
  const shown = [...plans].filter((p) => p.status !== "closed").sort((a, b) => a.position - b.position)
  if (shown.length === 0) return <p className="text-sm text-muted-foreground">{t("offer.empty")}</p>
  return (
    <div className="space-y-4">
      {shown.map((p) => (
        <PlanOffer key={`${p.id}-${p.version}`} plan={p} />
      ))}
    </div>
  )
}
