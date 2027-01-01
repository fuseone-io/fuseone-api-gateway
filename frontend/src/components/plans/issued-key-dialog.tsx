// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState, useSyncExternalStore } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Copy } from "lucide-react"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import {
  type IssuedPlanKey,
  acknowledgeIssuedPlanKey,
  issuedPlanKey,
  registerIssuedPlanKeyHost,
  showsIssuedPlanKey,
  subscribeIssuedPlanKey,
} from "@/lib/issued-plan-keys"
import { useEnvironmentStore } from "@/stores/environment-store"

/**
 * Shows the plan keys just issued, one at a time, once each, with the environment it was issued
 * in and whom for (the application and subscription). primary marks the host that outlives an environment switch (the
 * dashboard's environment scope); without one mounted, the first other host
 * shows it.
 */
export function IssuedPlanKeyDialog({ primary = false }: { primary?: boolean }) {
  const [me] = useState(() => Symbol("issued-plan-key"))
  useEffect(() => registerIssuedPlanKeyHost(me, primary), [me, primary])
  const issued = useSyncExternalStore(
    subscribeIssuedPlanKey,
    () => (showsIssuedPlanKey(me) ? issuedPlanKey() : null),
    () => null,
  )
  return issued ? <IssuedKey issued={issued} /> : null
}

function IssuedKey({ issued }: { issued: IssuedPlanKey }) {
  const t = useTranslations("apiPlans")
  const environment = useEnvironmentStore((s) =>
    s.environments.find((e) => e.id === issued.environmentId)?.name ?? issued.environmentId ?? "")

  const copy = async (token: string) => {
    try {
      if (!navigator.clipboard) throw new Error("no clipboard")
      await navigator.clipboard.writeText(token)
      toast.success(t("keys.copied"))
    } catch {
      toast.error(t("keys.copyFailed"))
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) acknowledgeIssuedPlanKey() }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{t("keys.title")}</DialogTitle>
          <DialogDescription>{t("keys.once")}</DialogDescription>
        </DialogHeader>
        <p className="text-sm text-muted-foreground">{t("keys.issuedIn", { environment })}</p>
        <p className="text-sm text-muted-foreground" data-testid="issued-key-recipient">
          {t("keys.issuedFor", {
            application: issued.applicationName ?? issued.applicationId ?? t("keys.unknownApplication"),
            subscription: issued.subscriptionId,
          })}
        </p>
        <div className="flex gap-2">
          <Input readOnly value={issued.token} className="font-mono text-xs" aria-label={t("keys.title")} />
          <Button
            variant="outline"
            size="icon"
            aria-label={t("keys.copy")}
            onClick={() => void copy(issued.token)}
          >
            <Copy className="h-4 w-4" />
          </Button>
        </div>
        <DialogFooter>
          <Button onClick={acknowledgeIssuedPlanKey}>{t("keys.done")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
