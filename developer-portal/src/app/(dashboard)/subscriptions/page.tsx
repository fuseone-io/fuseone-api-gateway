// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useSessionExpiry } from "@/lib/session-expiry";
import { useEffect, useState } from "react";
import Link from "next/link";
import { Loader2, Layers, ExternalLink } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { portalApi, type PortalSubscription } from "@/lib/api-client";
import { useStatusLabel } from "@/lib/labels";

const statusColors: Record<string, string> = {
  active: "bg-emerald-500/10 text-emerald-600 border-emerald-500/20",
  pending: "bg-amber-500/10 text-amber-600 border-amber-500/20",
  suspended: "bg-red-500/10 text-red-600 border-red-500/20",
  revoked: "bg-gray-500/10 text-gray-600 border-gray-500/20",
};

export default function SubscriptionsPage() {
  const [subscriptions, setSubscriptions] = useState<PortalSubscription[]>([]);
  const [loadFailed, setLoadFailed] = useState(false);
  const [loading, setLoading] = useState(true);
  const sessionExpired = useSessionExpiry();
  const t = useTranslations("subscriptions");
  const tCommon = useTranslations("common");
  const format = useFormatter();
  const status = useStatusLabel();

  useEffect(() => {
    portalApi
      .listMySubscriptions()
      .then((r) => setSubscriptions(r.subscriptions || []))
      .catch((err) => {
        if (!sessionExpired(err)) setLoadFailed(true);
      })
      .finally(() => setLoading(false));
  }, [sessionExpired]);

  return (
    <div className="mx-auto max-w-5xl">
      <div className="mb-8 flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-2xl font-bold text-foreground">{t("title")}</h1>
          <p className="mt-1 text-muted-foreground">
            {t("subtitle")}
          </p>
        </div>
        <Button asChild>
          <Link href="/apis">{tCommon("browseApis")}</Link>
        </Button>
      </div>

      {loading ? (
        <div className="flex items-center justify-center py-20">
          <Loader2 className="h-8 w-8 animate-spin text-primary" />
        </div>
      ) : loadFailed ? (
        <p role="alert" className="text-sm text-destructive">
          {t("loadFailed")}
        </p>
      ) : subscriptions.length === 0 ? (
        <div className="rounded-2xl border bg-card p-12 text-center shadow-[0_1px_4px_rgba(0,0,0,0.08)]">
          <div className="mx-auto mb-4 flex h-14 w-14 items-center justify-center rounded-2xl bg-muted">
            <Layers className="h-7 w-7 text-muted-foreground" />
          </div>
          <h3 className="text-lg font-medium text-foreground">{t("empty")}</h3>
          <p className="mt-1 text-sm text-muted-foreground">
            {t("emptyText")}
          </p>
          <Button className="mt-4" asChild>
            <Link href="/apis">{tCommon("browseApis")}</Link>
          </Button>
        </div>
      ) : (
        <div className="space-y-3">
          {subscriptions.map((sub) => (
            <div
              key={sub.id}
              className="flex flex-col gap-4 rounded-xl border bg-card p-5 shadow-[0_1px_4px_rgba(0,0,0,0.08)] sm:flex-row sm:items-center sm:justify-between"
            >
              <div className="flex items-center gap-4">
                <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-primary/10">
                  <Layers className="h-5 w-5 text-primary" />
                </div>
                <div>
                  <p className="font-medium text-foreground">{sub.api_name}</p>
                  <p className="text-sm text-muted-foreground">
                    {tCommon("plan", { name: sub.plan_name })}
                  </p>
                </div>
              </div>

              <div className="flex flex-wrap items-center gap-3">
                <Badge
                  variant="outline"
                  className={statusColors[sub.status] || ""}
                >
                  {status(sub.status)}
                </Badge>
                <span className="text-xs text-muted-foreground">
                  {format.dateTime(new Date(sub.requested_at), { dateStyle: "medium" })}
                </span>
                {sub.status === "active" && !sub.has_key && (
                  <Button variant="outline" size="sm" asChild>
                    <Link href="/keys">{t("generateKey")}</Link>
                  </Button>
                )}
                <Button variant="ghost" size="sm" asChild>
                  <Link href={`/apis/${sub.api_definition_id}`} aria-label={t("open", { api: sub.api_name })}>
                    <ExternalLink className="h-3.5 w-3.5" />
                  </Link>
                </Button>
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
