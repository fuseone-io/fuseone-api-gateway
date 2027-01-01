// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Boxes, Plus } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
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
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Textarea } from "@/components/ui/textarea"
import { PageHeader } from "@/components/page-header"
import { usePlansStore } from "@/stores/plans-store"
import { SessionEnded } from "@/components/session-ended"
import type { PlanApplication } from "@/types/plans"

const SLUG = /^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$/

// The applications of the plans model: what subscribes to an API's plans.
// The legacy model, consumers, has its own pages.
//
// The page lives as long as the sign-in session (see the API plans page).
export default function PlanApplicationsPage() {
  const session = usePlansStore((s) => s.session)
  const ended = usePlansStore((s) => s.ended)
  return ended ? <SessionEnded /> : <SessionPage key={session} />
}

function SessionPage() {
  const t = useTranslations("planApplications")
  const applications = usePlansStore((s) => s.applications)
  const loading = usePlansStore((s) => s.loading)
  const loadApplications = usePlansStore((s) => s.loadApplications)
  const createApplication = usePlansStore((s) => s.createApplication)
  const archiveApplication = usePlansStore((s) => s.archiveApplication)
  const [creating, setCreating] = useState(false)
  const [draft, setDraft] = useState({ slug: "", name: "", description: "" })
  const [archiving, setArchiving] = useState<PlanApplication | null>(null)

  useEffect(() => {
    void loadApplications()
  }, [loadApplications])

  const create = async () => {
    try {
      await createApplication(draft)
      toast.success(t("created"))
      setCreating(false)
      setDraft({ slug: "", name: "", description: "" })
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  const archive = async () => {
    if (!archiving) return
    try {
      await archiveApplication(archiving.id)
      toast.success(t("archived"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    } finally {
      setArchiving(null)
    }
  }

  const sorted = [...applications].sort((a, b) => a.slug.localeCompare(b.slug))

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<Boxes className="h-6 w-6" />}
        actions={
          <Button onClick={() => setCreating(true)}>
            <Plus className="mr-1 h-4 w-4" />
            {t("new")}
          </Button>
        }
      />
      {loading && applications.length === 0 ? (
        <Skeleton className="h-40 w-full" />
      ) : sorted.length === 0 ? (
        <p className="text-sm text-muted-foreground">{t("empty")}</p>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("slug")}</TableHead>
              <TableHead>{t("name")}</TableHead>
              <TableHead>{t("descriptionLabel")}</TableHead>
              <TableHead>{t("status")}</TableHead>
              <TableHead />
            </TableRow>
          </TableHeader>
          <TableBody>
            {sorted.map((a) => (
              <TableRow key={a.id}>
                <TableCell className="font-mono text-xs">{a.slug}</TableCell>
                <TableCell>{a.name}</TableCell>
                <TableCell className="text-muted-foreground">{a.description}</TableCell>
                <TableCell>
                  <Badge variant="outline">{t(`statuses.${a.status}`)}</Badge>
                </TableCell>
                <TableCell className="text-right">
                  {a.status === "active" && (
                    <Button size="sm" variant="ghost" onClick={() => setArchiving(a)}>
                      {t("archive")}
                    </Button>
                  )}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}

      <Dialog open={creating} onOpenChange={setCreating}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t("new")}</DialogTitle>
            <DialogDescription>{t("newDescription")}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="app-slug">{t("slug")}</Label>
              <Input id="app-slug" value={draft.slug} onChange={(e) => setDraft({ ...draft, slug: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="app-name">{t("name")}</Label>
              <Input id="app-name" value={draft.name} onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="app-description">{t("descriptionLabel")}</Label>
              <Textarea
                id="app-description"
                value={draft.description}
                onChange={(e) => setDraft({ ...draft, description: e.target.value })}
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreating(false)}>
              {t("cancel")}
            </Button>
            <Button onClick={create} disabled={!SLUG.test(draft.slug) || draft.name.trim() === ""}>
              {t("create")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={archiving !== null} onOpenChange={(open) => { if (!open) setArchiving(null) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("archiveTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t("archiveDescription", { name: archiving?.name ?? "" })}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t("cancel")}</AlertDialogCancel>
            <AlertDialogAction onClick={archive}>{t("archiveConfirm")}</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
