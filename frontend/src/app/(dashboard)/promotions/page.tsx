// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { ArrowRight, ArrowRightLeft, Check, X, Rocket, Clock, AlertTriangle, Undo2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Textarea } from "@/components/ui/textarea"
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { PromotionChanges, promotionRunnable } from "@/components/diff-viewer"
import { api, ApiError } from "@/lib/api-client"
import { rollbackAvailability } from "@/lib/promotions"
import { useEnvironmentStore } from "@/stores/environment-store"
import { useEventApiStore } from "@/stores/event-api-store"
import type { PromotionRequest } from "@/types/promotion"
import Link from "next/link"

const STATUS_BADGE: Record<string, { labelKey: string; className: string; icon: typeof Clock }> = {
  pending: { labelKey: "statusPending", className: "bg-amber-500/15 text-amber-600 border-amber-500/30", icon: Clock },
  approved: { labelKey: "statusApproved", className: "bg-blue-500/15 text-blue-600 border-blue-500/30", icon: Check },
  rejected: { labelKey: "statusRejected", className: "bg-red-500/15 text-red-600 border-red-500/30", icon: X },
  deployed: { labelKey: "statusDeployed", className: "bg-green-500/15 text-green-600 border-green-500/30", icon: Rocket },
  failed: { labelKey: "statusFailed", className: "bg-red-500/15 text-red-600 border-red-500/30", icon: AlertTriangle },
  rolled_back: { labelKey: "statusRolledBack", className: "bg-slate-500/15 text-slate-600 border-slate-500/30", icon: Undo2 },
}

export default function PromotionsPage() {
  const t = useTranslations("promotions")
  const tc = useTranslations("common")
  const [promotions, setPromotions] = useState<PromotionRequest[]>([])
  const [loading, setLoading] = useState(true)
  const [statusFilter, setStatusFilter] = useState<string>("all")
  const [selectedPromo, setSelectedPromo] = useState<PromotionRequest | null>(null)
  const [reviewComment, setReviewComment] = useState("")
  const [executing, setExecuting] = useState(false)
  const [confirmRollback, setConfirmRollback] = useState(false)
  const [rollingBack, setRollingBack] = useState(false)
  const { environments, fetchEnvironments } = useEnvironmentStore()
  const { eventApis, fetchEventApis } = useEventApiStore()
  const hasEventApiPromotions = promotions.some((p) => p.event_api_id)

  useEffect(() => {
    fetchEnvironments()
  }, [fetchEnvironments])

  useEffect(() => {
    // Names for the Event APIs' promotions; without kafka:read they show
    // as Event APIs, unnamed.
    if (hasEventApiPromotions && eventApis.length === 0) fetchEventApis().catch(() => {})
  }, [hasEventApiPromotions, eventApis.length, fetchEventApis])

  const eventApiSubject = (promo: PromotionRequest) => {
    if (!promo.event_api_id) return null
    const name = eventApis.find((e) => e.id === promo.event_api_id)?.name
    return (
      <Badge variant="outline" className="text-[10px]">
        <Link href={`/events/event-apis/${promo.event_api_id}`} onClick={(e) => e.stopPropagation()}>
          {name ? t("eventApiNamed", { name }) : t("eventApi")}
        </Link>
      </Badge>
    )
  }

  useEffect(() => {
    loadPromotions()
  }, [statusFilter])

  const loadPromotions = async () => {
    try {
      const params: { status?: string } = {}
      if (statusFilter !== "all") params.status = statusFilter
      const data = await api.listPromotions(params)
      setPromotions(data || [])
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("failedToLoad"))
    } finally {
      setLoading(false)
    }
  }

  const getEnvName = (envId: string) => {
    const env = environments.find((e) => e.id === envId)
    return env?.name || envId.slice(0, 8)
  }

  const getEnvColor = (envId: string) => {
    const env = environments.find((e) => e.id === envId)
    return env?.color || "#6b7280"
  }

  const handleReview = async (action: "approve" | "reject") => {
    if (!selectedPromo) return
    try {
      const result = await api.reviewPromotion(selectedPromo.id, { action, comment: reviewComment })
      setPromotions((prev) => prev.map((p) => (p.id === result.id ? result : p)))
      setSelectedPromo(result)
      setReviewComment("")
      toast.success(action === "approve" ? t("promotionApproved") : t("promotionRejected"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("failedToReview"))
    }
  }

  const handleExecute = async () => {
    if (!selectedPromo) return
    setExecuting(true)
    try {
      const result = await api.executePromotion(selectedPromo.id)
      setPromotions((prev) => prev.map((p) => (p.id === result.id ? result : p)))
      setSelectedPromo(result)
      toast.success(t("promotionDeployed"))
    } catch (err) {
      // The target moved since the review: this promotion is not run; ask a new one.
      if (err instanceof ApiError && err.code === "PROMOTION_REVIEW_STALE") toast.error(t("reviewStale"))
      else toast.error(err instanceof Error ? err.message : t("failedToExecute"))
    } finally {
      setExecuting(false)
    }
  }

  const handleRollback = async () => {
    if (!selectedPromo) return
    setRollingBack(true)
    try {
      const result = await api.rollbackPromotion(selectedPromo.id)
      setPromotions((prev) => prev.map((p) => (p.id === result.id ? result : p)))
      setSelectedPromo(result)
      toast.success(t("promotionRolledBack"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("failedToRollback"))
    } finally {
      setRollingBack(false)
      setConfirmRollback(false)
    }
  }

  const selectedRollback = selectedPromo ? rollbackAvailability(selectedPromo) : null

  if (loading) {
    return (
      <div className="space-y-6">
        <PageHeader
          title={t("title")}
          description={t("description")}
          icon={<ArrowRightLeft className="h-6 w-6" />}
        />
        <Skeleton className="h-[400px] rounded-xl" />
      </div>
    )
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<ArrowRightLeft className="h-6 w-6" />}
        actions={
          <Select value={statusFilter} onValueChange={setStatusFilter}>
            <SelectTrigger className="w-40">
              <SelectValue placeholder={t("filterStatus")} />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">{tc("all")}</SelectItem>
              <SelectItem value="pending">{t("statusPending")}</SelectItem>
              <SelectItem value="approved">{t("statusApproved")}</SelectItem>
              <SelectItem value="rejected">{t("statusRejected")}</SelectItem>
              <SelectItem value="deployed">{t("statusDeployed")}</SelectItem>
              <SelectItem value="failed">{t("statusFailed")}</SelectItem>
              <SelectItem value="rolled_back">{t("statusRolledBack")}</SelectItem>
            </SelectContent>
          </Select>
        }
      />

      {promotions.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-12 text-center">
          <ArrowRight className="h-12 w-12 text-muted-foreground/50 mb-4" />
          <h3 className="text-lg font-medium">{t("noPromotions")}</h3>
          <p className="text-sm text-muted-foreground mt-1">
            {t("noPromotionsDesc")}
          </p>
        </div>
      ) : (
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("promotion")}</TableHead>
                <TableHead>{tc("status")}</TableHead>
                <TableHead>{t("requested")}</TableHead>
                <TableHead className="text-right">{tc("actions")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {promotions.map((promo) => {
                const status = STATUS_BADGE[promo.status] || STATUS_BADGE.pending
                return (
                  <TableRow
                    key={promo.id}
                    className="cursor-pointer hover:bg-muted/50"
                    onClick={() => setSelectedPromo(promo)}
                  >
                    <TableCell>
                      <div className="flex items-center gap-2">
                        <span
                          className="h-2.5 w-2.5 rounded-full shrink-0"
                          style={{ backgroundColor: getEnvColor(promo.source_env_id) }}
                        />
                        <span className="text-sm font-medium">{getEnvName(promo.source_env_id)}</span>
                        <ArrowRight className="h-3.5 w-3.5 text-muted-foreground" />
                        <span
                          className="h-2.5 w-2.5 rounded-full shrink-0"
                          style={{ backgroundColor: getEnvColor(promo.target_env_id) }}
                        />
                        <span className="text-sm font-medium">{getEnvName(promo.target_env_id)}</span>
                        {eventApiSubject(promo)}
                      </div>
                    </TableCell>
                    <TableCell>
                      <Badge variant="outline" className={`text-xs ${status.className}`}>
                        {t(status.labelKey)}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-sm text-muted-foreground">
                      {new Date(promo.requested_at).toLocaleString()}
                    </TableCell>
                    <TableCell className="text-right">
                      {promo.status === "pending" && (
                        <div className="flex justify-end gap-1">
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-7 text-xs"
                            onClick={(e) => { e.stopPropagation(); setSelectedPromo(promo) }}
                          >
                            {t("review")}
                          </Button>
                        </div>
                      )}
                      {promo.status === "approved" && !promotionRunnable(promo.diff_summary) && (
                        <Button
                          size="sm"
                          variant="outline"
                          className="h-7 text-xs"
                          onClick={(e) => { e.stopPropagation(); setSelectedPromo(promo) }}
                        >
                          {t("review")}
                        </Button>
                      )}
                      {promo.status === "approved" && promotionRunnable(promo.diff_summary) && (
                        <Button
                          size="sm"
                          className="h-7 text-xs"
                          onClick={(e) => {
                            e.stopPropagation()
                            setSelectedPromo(promo)
                          }}
                        >
                          <Rocket className="mr-1 h-3 w-3" />
                          {t("execute")}
                        </Button>
                      )}
                      {rollbackAvailability(promo)?.available && (
                        <Button
                          size="sm"
                          variant="outline"
                          className="h-7 text-xs"
                          onClick={(e) => {
                            e.stopPropagation()
                            setSelectedPromo(promo)
                            setConfirmRollback(true)
                          }}
                        >
                          <Undo2 className="mr-1 h-3 w-3" />
                          {t("rollback")}
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        </div>
      )}

      {/* Detail dialog */}
      <Dialog open={!!selectedPromo} onOpenChange={(open) => { if (!open) setSelectedPromo(null) }}>
        <DialogContent className="sm:max-w-2xl max-h-[80vh] overflow-y-auto">
          {selectedPromo && (
            <>
              <DialogHeader>
                <DialogTitle className="flex items-center gap-2">
                  <span
                    className="h-3 w-3 rounded-full shrink-0"
                    style={{ backgroundColor: getEnvColor(selectedPromo.source_env_id) }}
                  />
                  {getEnvName(selectedPromo.source_env_id)}
                  <ArrowRight className="h-4 w-4 text-muted-foreground" />
                  <span
                    className="h-3 w-3 rounded-full shrink-0"
                    style={{ backgroundColor: getEnvColor(selectedPromo.target_env_id) }}
                  />
                  {getEnvName(selectedPromo.target_env_id)}
                </DialogTitle>
                <DialogDescription className="flex items-center gap-2">
                  {t("requestedAt", { date: new Date(selectedPromo.requested_at).toLocaleString() })}
                  {eventApiSubject(selectedPromo)}
                </DialogDescription>
              </DialogHeader>

              <div className="space-y-4">
                {/* Status */}
                <div className="flex items-center gap-2">
                  <span className="text-sm text-muted-foreground">{tc("status")}:</span>
                  <Badge variant="outline" className={`text-xs ${(STATUS_BADGE[selectedPromo.status] || STATUS_BADGE.pending).className}`}>
                    {t((STATUS_BADGE[selectedPromo.status] || STATUS_BADGE.pending).labelKey)}
                  </Badge>
                </div>

                {selectedPromo.rolled_back_at && (
                  <p className="text-sm text-muted-foreground">
                    {t("rolledBackAt", { date: new Date(selectedPromo.rolled_back_at).toLocaleString() })}
                  </p>
                )}

                {selectedRollback && !selectedRollback.available && (
                  <p className="rounded-md border border-dashed p-3 text-sm text-muted-foreground">
                    {t(selectedRollback.reason)}
                  </p>
                )}

                {/* Review comment */}
                {selectedPromo.review_comment && (
                  <div className="rounded-md border p-3 text-sm">
                    <span className="text-muted-foreground">{t("reviewComment")}: </span>
                    {selectedPromo.review_comment}
                  </div>
                )}

                {/* Diff */}
                <PromotionChanges diff={selectedPromo.diff_summary} />

                {/* Review actions */}
                {selectedPromo.status === "pending" && (
                  <div className="space-y-3 pt-2">
                    <Textarea
                      placeholder={t("reviewCommentPlaceholder")}
                      value={reviewComment}
                      onChange={(e) => setReviewComment(e.target.value)}
                      rows={2}
                    />
                    <div className="flex gap-2">
                      <Button
                        variant="outline"
                        className="flex-1"
                        onClick={() => handleReview("reject")}
                      >
                        <X className="mr-1.5 h-4 w-4" />
                        {t("reject")}
                      </Button>
                      {/* One that cannot run is only rejected: a new one is asked once the target allows it. */}
                      {promotionRunnable(selectedPromo.diff_summary) && (
                        <Button className="flex-1" onClick={() => handleReview("approve")}>
                          <Check className="mr-1.5 h-4 w-4" />
                          {t("approve")}
                        </Button>
                      )}
                    </div>
                  </div>
                )}
              </div>

              <DialogFooter>
                {selectedPromo.status === "approved" && promotionRunnable(selectedPromo.diff_summary) && (
                  <Button onClick={handleExecute} disabled={executing}>
                    <Rocket className="mr-1.5 h-4 w-4" />
                    {executing ? tc("deploying") : t("deployToTarget")}
                  </Button>
                )}
                {selectedRollback?.available && (
                  <Button variant="outline" onClick={() => setConfirmRollback(true)} disabled={rollingBack}>
                    <Undo2 className="mr-1.5 h-4 w-4" />
                    {rollingBack ? t("rollingBack") : t("rollback")}
                  </Button>
                )}
              </DialogFooter>
            </>
          )}
        </DialogContent>
      </Dialog>

      <AlertDialog open={confirmRollback && !!selectedRollback?.available} onOpenChange={(open) => { if (!open && !rollingBack) setConfirmRollback(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("rollbackConfirmTitle")}</AlertDialogTitle>
            <AlertDialogDescription>
              {selectedPromo && t("rollbackConfirmDesc", { target: getEnvName(selectedPromo.target_env_id) })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={rollingBack}>{tc("cancel")}</AlertDialogCancel>
            <AlertDialogAction
              disabled={rollingBack}
              onClick={(e) => {
                e.preventDefault()
                handleRollback()
              }}
            >
              {rollingBack ? t("rollingBack") : t("rollbackConfirm")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
