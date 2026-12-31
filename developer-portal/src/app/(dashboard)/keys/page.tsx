// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useSessionExpiry } from "@/lib/session-expiry";
import { useEffect, useState } from "react";
import Link from "next/link";
import { AlertTriangle, Check, Copy, Key, Loader2, RefreshCw } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  errorMessage,
  isPermissionDenied,
  portalApi,
  type IssuedKey,
  type PortalSubscription,
} from "@/lib/api-client";
import { useStatusLabel } from "@/lib/labels";

const statusColors: Record<string, string> = {
  active: "bg-emerald-500/10 text-emerald-600 border-emerald-500/20",
  pending: "bg-amber-500/10 text-amber-600 border-amber-500/20",
  suspended: "bg-red-500/10 text-red-600 border-red-500/20",
};

// KeysPage lists the developer's subscriptions with their key: one key per
// subscription, for its API alone. A key is shown once, when generated, and
// kept only in this page's memory until its dialog is closed.
export default function KeysPage() {
  const [subscriptions, setSubscriptions] = useState<PortalSubscription[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadFailed, setLoadFailed] = useState(false);
  const [confirmIssue, setConfirmIssue] = useState<PortalSubscription | null>(null);
  const [issuing, setIssuing] = useState<string | null>(null);
  const [issued, setIssued] = useState<{ sub: PortalSubscription; key: IssuedKey } | null>(null);
  const [copied, setCopied] = useState(false);
  const sessionExpired = useSessionExpiry();
  const t = useTranslations("keys");
  const tCommon = useTranslations("common");
  const format = useFormatter();
  const status = useStatusLabel();

  useEffect(() => {
    portalApi
      .listMySubscriptions()
      .then((r) => setSubscriptions(r.subscriptions.filter((s) => s.status !== "revoked")))
      .catch((err) => {
        if (!sessionExpired(err)) setLoadFailed(true);
      })
      .finally(() => setLoading(false));
  }, [sessionExpired]);

  const issue = async (sub: PortalSubscription) => {
    // Every response needs its own uninterrupted chance to be copied.
    if (issuing !== null || issued) return;
    setConfirmIssue(null);
    setIssuing(sub.id);
    try {
      const key = await portalApi.issueKey(sub.id);
      setSubscriptions((all) =>
        all.map((s) => (s.id === sub.id ? { ...s, has_key: true, key_issued_at: key.issued_at } : s))
      );
      setCopied(false);
      setIssued({ sub, key });
    } catch (err) {
      if (sessionExpired(err)) return;
      toast.error(isPermissionDenied(err) ? t("issueForbidden") : errorMessage(err, t("issueFailed")));
    } finally {
      setIssuing(null);
    }
  };

  const copy = async (key: string) => {
    try {
      await navigator.clipboard.writeText(key);
      setCopied(true);
    } catch {
      toast.error(t("copyFailed"));
    }
  };

  // Closing the dialog forgets the key.
  const closeIssued = () => {
    setIssued(null);
    setCopied(false);
  };

  return (
    <div className="mx-auto max-w-5xl">
      <div className="mb-8">
        <h1 className="text-2xl font-bold text-foreground">{t("title")}</h1>
        <p className="mt-1 text-muted-foreground">
          {t.rich("intro", {
            code: (chunks) => <code className="rounded bg-muted px-1 py-0.5 text-xs">{chunks}</code>,
          })}
        </p>
      </div>

      {loading ? (
        <div className="flex items-center justify-center py-20">
          <Loader2 className="h-8 w-8 animate-spin text-primary" />
        </div>
      ) : loadFailed ? (
        <div role="alert" className="rounded-2xl border border-red-500/30 bg-red-500/5 p-8 text-center text-sm text-red-600">
          {t("loadFailed")}
        </div>
      ) : subscriptions.length === 0 ? (
        <div className="rounded-2xl border bg-card p-12 text-center shadow-[0_1px_4px_rgba(0,0,0,0.08)]">
          <div className="mx-auto mb-4 flex h-14 w-14 items-center justify-center rounded-2xl bg-muted">
            <Key className="h-7 w-7 text-muted-foreground" />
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
              data-subscription
              className="rounded-xl border bg-card p-5 shadow-[0_1px_4px_rgba(0,0,0,0.08)]"
            >
              <div className="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
                <div className="flex items-center gap-4">
                  <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-emerald-500/10">
                    <Key className="h-5 w-5 text-emerald-500" />
                  </div>
                  <div>
                    <p className="font-medium text-foreground">{sub.api_name}</p>
                    <p className="text-sm text-muted-foreground">{tCommon("plan", { name: sub.plan_name })}</p>
                  </div>
                </div>
                <Badge variant="outline" className={`w-fit ${statusColors[sub.status] || ""}`}>
                  {status(sub.status)}
                </Badge>
              </div>

              <div className="mt-4 flex flex-col gap-3 rounded-lg bg-muted p-3 text-sm sm:flex-row sm:items-center sm:justify-between">
                {sub.status === "active" ? (
                  <>
                    <span className="text-muted-foreground">
                      {sub.has_key && sub.key_issued_at
                        ? t("generatedOn", {
                            date: format.dateTime(new Date(sub.key_issued_at), {
                              dateStyle: "medium",
                              timeStyle: "short",
                            }),
                          })
                        : sub.has_key
                          ? t("generated")
                          : t("noKey")}
                    </span>
                    <Button
                      size="sm"
                      variant={sub.has_key ? "outline" : "default"}
                      disabled={issuing !== null || !!issued}
                      onClick={() => setConfirmIssue(sub)}
                    >
                      {issuing === sub.id ? (
                        <Loader2 className="mr-2 h-4 w-4 animate-spin" />
                      ) : sub.has_key ? (
                        <RefreshCw className="mr-2 h-4 w-4" />
                      ) : (
                        <Key className="mr-2 h-4 w-4" />
                      )}
                      {sub.has_key ? t("rotate") : t("generate")}
                    </Button>
                  </>
                ) : sub.status === "pending" ? (
                  <span className="text-muted-foreground">
                    {t("pending")}
                  </span>
                ) : (
                  <span className="text-muted-foreground">
                    {sub.has_key ? t("suspendedWithKey") : t("suspendedNoKey")}
                  </span>
                )}
              </div>
            </div>
          ))}
        </div>
      )}

      {/* The same POST replaces any existing key, even if this tab still shows Generate. */}
      <Dialog open={!!confirmIssue} onOpenChange={(open) => !open && setConfirmIssue(null)}>
        <DialogContent className="max-h-[calc(100dvh-2rem)] grid-cols-1 overflow-y-auto [overflow-wrap:anywhere]">
          <DialogHeader>
            <DialogTitle className="pr-6">
              {confirmIssue?.has_key
                ? t("confirmRotateTitle", { api: confirmIssue.api_name })
                : t("confirmGenerateTitle", { api: confirmIssue?.api_name ?? "" })}
            </DialogTitle>
            <DialogDescription>
              {confirmIssue?.has_key ? t("confirmRotateText") : t("confirmGenerateText")}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setConfirmIssue(null)}>
              {tCommon("cancel")}
            </Button>
            <Button disabled={issuing !== null} onClick={() => confirmIssue && issue(confirmIssue)}>
              {confirmIssue?.has_key ? t("rotate") : t("generate")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* The key, shown once */}
      <Dialog open={!!issued} onOpenChange={(open) => !open && closeIssued()}>
        <DialogContent className="max-h-[calc(100dvh-2rem)] grid-cols-1 overflow-y-auto [overflow-wrap:anywhere]">
          <DialogHeader>
            <DialogTitle className="pr-6">{t("issuedTitle", { api: issued?.sub.api_name ?? "" })}</DialogTitle>
            <DialogDescription>
              {t("issuedText")}
            </DialogDescription>
          </DialogHeader>
          {issued && (
            <div className="space-y-3">
              <div className="flex items-center gap-2">
                <Input
                  readOnly
                  value={issued.key.key}
                  aria-label={t("keyLabel")}
                  className="font-mono text-sm"
                  onFocus={(e) => e.currentTarget.select()}
                />
                <Button variant="outline" size="icon" aria-label={t("copy")} onClick={() => copy(issued.key.key)}>
                  {copied ? <Check className="h-4 w-4 text-emerald-500" /> : <Copy className="h-4 w-4" />}
                </Button>
              </div>
              {issued.key.pending_environments > 0 && (
                <p className="flex items-start gap-2 rounded-md bg-amber-500/10 p-3 text-xs text-amber-700">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                  {t("pendingEnvironments", { count: issued.key.pending_environments })}
                </p>
              )}
              {(issued.key.unconfirmed_environments ?? 0) > 0 && (
                <p className="flex items-start gap-2 rounded-md bg-amber-500/10 p-3 text-xs text-amber-700">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                  {t("unconfirmedEnvironments", { count: issued.key.unconfirmed_environments ?? 0 })}
                </p>
              )}
            </div>
          )}
          <DialogFooter>
            <Button onClick={closeIssued}>{t("stored")}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
