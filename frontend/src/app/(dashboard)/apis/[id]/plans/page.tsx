// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useParams } from "next/navigation"
import Link from "next/link"
import { useTranslations } from "next-intl"
import { ArrowLeft, CreditCard } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { PageHeader } from "@/components/page-header"
import { AdhesionCard } from "@/components/plans/adhesion-card"
import { PlansTable } from "@/components/plans/plans-table"
import { SubscriptionsTable } from "@/components/plans/subscriptions-table"
import { OfferEditor } from "@/components/plans/offer-editor"
import { api } from "@/lib/api-client"
import { useEnvironmentStore } from "@/stores/environment-store"
import { usePlansStore } from "@/stores/plans-store"
import { SessionEnded } from "@/components/session-ended"

// An API's plans: who may call it and how ("Security and access"), and
// how its plans show in the developer portal ("Portal offer").
//
// The page lives as long as the sign-in session: a new one mounts it
// afresh (title, dialogs and drafts of the last one gone, read again as
// the new identity); one ended elsewhere leaves only a way to sign in.
export default function ApiPlansPage() {
  const session = usePlansStore((s) => s.session)
  const ended = usePlansStore((s) => s.ended)
  return ended ? <SessionEnded /> : <SessionPage key={session} />
}

function SessionPage() {
  const t = useTranslations("apiPlans")
  const params = useParams()
  const id = params.id as string
  const environment = useEnvironmentStore((s) => s.activeEnvironmentId)
  const load = usePlansStore((s) => s.load)
  const failed = usePlansStore((s) => s.failed)
  // Only what was read for this API in this environment is shown.
  const loaded = usePlansStore((s) => s.ready && s.apiId === id && s.environmentId === environment)
  const [name, setName] = useState<string | null>(null)

  useEffect(() => {
    void load(id)
  }, [id, environment, load])

  useEffect(() => {
    let current = true
    api.getApi(id).then((rec) => { if (current) setName(rec?.name ?? null) }, () => {})
    return () => { current = false }
  }, [id])

  return (
    <div className="space-y-6">
      <div className="flex items-center gap-2">
        <Button variant="ghost" size="sm" asChild>
          <Link href={`/apis/${id}`}>
            <ArrowLeft className="mr-1 h-4 w-4" />
            {t("back")}
          </Link>
        </Button>
      </div>
      <PageHeader
        title={name ? t("titleOf", { name }) : t("title")}
        description={t("description")}
        icon={<CreditCard className="h-5 w-5" />}
      />
      {failed && <p className="text-sm text-destructive">{t("failed")}</p>}
      <Tabs defaultValue="security">
        <TabsList>
          <TabsTrigger value="security">{t("tabs.security")}</TabsTrigger>
          <TabsTrigger value="offer">{t("tabs.offer")}</TabsTrigger>
        </TabsList>
        <TabsContent value="security" className="space-y-4">
          {!loaded ? (
            <Skeleton className="h-40 w-full" />
          ) : (
            <>
              <AdhesionCard />
              <PlansTable />
              <SubscriptionsTable />
            </>
          )}
        </TabsContent>
        <TabsContent value="offer" className="space-y-4">
          {!loaded ? <Skeleton className="h-40 w-full" /> : <OfferEditor />}
        </TabsContent>
      </Tabs>
    </div>
  )
}
