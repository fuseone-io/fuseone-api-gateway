// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useState } from "react"
import { useTranslations } from "next-intl"
import Link from "next/link"
import { toast } from "sonner"
import {
  Plus,
  Pencil,
  Trash2,
  MoreHorizontal,
  ShieldCheck,
  Search,
  Lock,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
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
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { api } from "@/lib/api-client"
import { globalPoliciesAreFlows } from "@/lib/environments"
import { useEnvironmentStore } from "@/stores/environment-store"
import type { APISIXGlobalRule } from "@/types/apisix"

export default function GlobalRulesPage() {
  const env = useEnvironmentStore((s) => s.environments.find((e) => e.id === s.activeEnvironmentId))
  return globalPoliciesAreFlows(env) ? <GlobalPoliciesAreFlows /> : <GlobalRulesList />
}

/** On the FuseOne Gateway there are no global rules to list: they are flows. */
function GlobalPoliciesAreFlows() {
  const t = useTranslations("globalRules")
  return (
    <div className="space-y-6">
      <PageHeader title={t("title")} description={t("description")} />
      <div className="rounded-lg border bg-muted/30 p-6 space-y-3">
        <h3 className="font-semibold">{t("areFlowsTitle")}</h3>
        <p className="text-sm text-muted-foreground">{t("areFlowsBody")}</p>
        <Button asChild>
          <Link href="/platform-flows">{t("openFlows")}</Link>
        </Button>
      </div>
    </div>
  )
}

function GlobalRulesList() {
  const t = useTranslations("globalRules")
  const tc = useTranslations("common")
  const [rules, setRules] = useState<APISIXGlobalRule[]>([])
  const [loading, setLoading] = useState(true)
  const [deleteId, setDeleteId] = useState<string | null>(null)
  const [search, setSearch] = useState("")

  const fetchRules = () => {
    setLoading(true)
    api
      .listResource("global-rules")
      .then((data) => {
        const items = (data?.list || []).map((node) => node.value as APISIXGlobalRule)
        setRules(items)
      })
      .catch((err) => toast.error(err.message))
      .finally(() => setLoading(false))
  }

  useEffect(() => {
    fetchRules()
  }, [])

  const handleDelete = async () => {
    if (!deleteId) return
    try {
      await api.deleteResource("global-rules", deleteId)
      toast.success(t("policyDeleted"))
      fetchRules()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteId(null)
    }
  }

  function getPluginsCount(plugins?: Record<string, unknown>): number {
    return plugins ? Object.keys(plugins).length : 0
  }

  function isSystemRule(rule: APISIXGlobalRule): boolean {
    return rule.id === "fuseone_platform"
  }

  const filtered = useMemo(() => {
    let items = rules
    if (search) {
      const q = search.toLowerCase()
      items = items.filter(
        (r) =>
          (r.id || "").toLowerCase().includes(q) ||
          (r.plugins
            ? Object.keys(r.plugins).some((name) => name.toLowerCase().includes(q))
            : false)
      )
    }
    // System rules always appear first
    return [...items].sort((a, b) => {
      const aSystem = isSystemRule(a) ? 0 : 1
      const bSystem = isSystemRule(b) ? 0 : 1
      return aSystem - bSystem
    })
  }, [rules, search])

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<ShieldCheck className="h-6 w-6" />}
        actions={
          <Button asChild>
            <Link href="/global-rules/new">
              <Plus className="mr-2 h-4 w-4" />
              {t("newPolicy")}
            </Link>
          </Button>
        }
      />

      <div className="relative max-w-sm">
        <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
        <Input
          placeholder={t("searchPlaceholder")}
          className="pl-9"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
      </div>

      <div className="rounded-xl border bg-card shadow-sm overflow-hidden">
        <Table>
          <TableHeader>
            <TableRow className="bg-muted/50 hover:bg-muted/50">
              <TableHead>ID</TableHead>
              <TableHead>Plugins</TableHead>
              <TableHead className="w-[70px]" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading ? (
              Array.from({ length: 5 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: 3 }).map((_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-full" />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            ) : filtered.length === 0 ? (
              <TableRow>
                <TableCell colSpan={3} className="text-center py-12">
                  <div className="flex flex-col items-center gap-2">
                    <ShieldCheck className="h-8 w-8 text-muted-foreground" />
                    <p className="text-muted-foreground">
                      {search ? t("noSearchResults") : t("noPolicies")}
                    </p>
                    {!search && (
                      <Button asChild variant="outline" size="sm">
                        <Link href="/global-rules/new">{t("createFirstPolicy")}</Link>
                      </Button>
                    )}
                  </div>
                </TableCell>
              </TableRow>
            ) : (
              filtered.map((rule) => {
                const system = isSystemRule(rule)
                return (
                  <TableRow key={rule.id} className={system ? "bg-muted/30 hover:bg-muted/40" : "hover:bg-muted/50"}>
                    <TableCell className="font-mono text-sm">
                      <div className="flex items-center gap-2">
                        {system && (
                          <Badge variant="secondary" className="gap-1 text-xs font-normal">
                            <Lock className="h-3 w-3" />
                            Platform
                          </Badge>
                        )}
                        {rule.id}
                      </div>
                    </TableCell>
                    <TableCell>
                      <div className="flex flex-wrap gap-1">
                        {rule.plugins && Object.keys(rule.plugins).length > 0 ? (
                          <>
                            <Badge variant="secondary">
                              {getPluginsCount(rule.plugins)} plugin{getPluginsCount(rule.plugins) !== 1 ? "s" : ""}
                            </Badge>
                            {Object.keys(rule.plugins).slice(0, 3).map((name) => (
                              <Badge key={name} variant="outline" className="text-xs">
                                {name}
                              </Badge>
                            ))}
                            {Object.keys(rule.plugins).length > 3 && (
                              <Badge variant="outline" className="text-xs">
                                +{Object.keys(rule.plugins).length - 3} more
                              </Badge>
                            )}
                          </>
                        ) : (
                          <span className="text-muted-foreground">0</span>
                        )}
                      </div>
                    </TableCell>
                    <TableCell>
                      {system ? (
                        <span className="text-xs text-muted-foreground">{t("readOnly")}</span>
                      ) : (
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button variant="ghost" size="icon" className="h-8 w-8">
                              <MoreHorizontal className="h-4 w-4" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem asChild>
                              <Link href={`/global-rules/${rule.id}`}>
                                <Pencil className="mr-2 h-4 w-4" />
                                {tc("edit")}
                              </Link>
                            </DropdownMenuItem>
                            <DropdownMenuItem
                              className="text-destructive"
                              onClick={() => setDeleteId(rule.id!)}
                            >
                              <Trash2 className="mr-2 h-4 w-4" />
                              {tc("delete")}
                            </DropdownMenuItem>
                          </DropdownMenuContent>
                        </DropdownMenu>
                      )}
                    </TableCell>
                  </TableRow>
                )
              })
            )}
          </TableBody>
        </Table>
      </div>

      <AlertDialog open={!!deleteId} onOpenChange={() => setDeleteId(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("deleteTitle")}</AlertDialogTitle>
            <AlertDialogDescription>
              {t("deleteConfirm")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
            <AlertDialogAction onClick={handleDelete}>{tc("delete")}</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
