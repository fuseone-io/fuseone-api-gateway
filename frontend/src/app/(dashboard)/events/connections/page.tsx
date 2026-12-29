// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { ArrowLeft, Pencil, Plus, Trash2 } from "lucide-react"
import Link from "next/link"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { Switch } from "@/components/ui/switch"
import {
  Card,
  CardContent,
} from "@/components/ui/card"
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
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { useKafkaStore } from "@/stores/kafka-store"
import type { KafkaConnection } from "@/types/kafka"
import {
  SASL_MECHANISMS,
  NATS_AUTH_METHODS,
  SECURITY_PROTOCOLS,
  buildConnectionPayload,
  connectionUsesTLS,
  emptyConnectionForm,
  formFromConnection,
  isSaslProtocol,
  natsAuthMissing,
  natsStreamError,
  splitList,
  storedNatsMethods,
  storedSecrets,
  type ConnectionForm,
  type NatsAuth,
} from "@/lib/connection-form"

export default function KafkaConnectionsPage() {
  const t = useTranslations("kafka.connections")
  const tc = useTranslations("common")
  const { connections, loadingConnections, fetchConnections, createConnection, updateConnection, deleteConnection } = useKafkaStore()
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editingId, setEditingId] = useState<string | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<KafkaConnection | null>(null)
  const [form, setForm] = useState<ConnectionForm>(emptyConnectionForm)
  const [stored, setStored] = useState(storedSecrets(undefined))
  const storedMethods = storedNatsMethods(stored)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    fetchConnections()
  }, [fetchConnections])

  const handleOpenCreate = () => {
    setEditingId(null)
    setForm(emptyConnectionForm)
    setStored(storedSecrets(undefined))
    setDialogOpen(true)
  }

  const handleOpenEdit = (conn: KafkaConnection) => {
    setEditingId(conn.id)
    setForm(formFromConnection(conn))
    setStored(storedSecrets(conn))
    setDialogOpen(true)
  }

  const handleSave = async () => {
    if (!form.name.trim()) {
      toast.error(t("nameRequired"))
      return
    }

    if (form.connection_type === "kafka" && splitList(form.brokers).length === 0) {
      toast.error(t("brokersRequired"))
      return
    }
    if (form.connection_type === "nats" && splitList(form.nats_urls).length === 0) {
      toast.error(t("natsUrlsRequired"))
      return
    }
    if (natsAuthMissing(form, stored)) {
      toast.error(t(form.nats_auth ? "natsAuthRequired" : "natsAuthChoose"))
      return
    }
    const streamError = natsStreamError(form)
    if (streamError) {
      toast.error(t(streamError))
      return
    }
    const payload = buildConnectionPayload(form)

    setSaving(true)
    try {
      if (editingId) {
        await updateConnection(editingId, payload)
        toast.success(t("connectionUpdated"))
      } else {
        await createConnection(payload)
        toast.success(t("connectionCreated"))
      }
      setDialogOpen(false)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("saveFailed"))
    } finally {
      setSaving(false)
    }
  }

  const handleDelete = async () => {
    if (!deleteTarget) return
    try {
      await deleteConnection(deleteTarget.id)
      toast.success(t("connectionDeleted"))
      setDeleteTarget(null)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    }
  }

  if (loadingConnections) {
    return (
      <div className="space-y-6">
        <Skeleton className="h-9 w-48" />
        <Skeleton className="h-10 w-full" />
        {Array.from({ length: 4 }).map((_, i) => (
          <Skeleton key={i} className="h-12 w-full" />
        ))}
      </div>
    )
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        actions={
          <div className="flex items-center gap-2">
            <Button variant="outline" asChild>
              <Link href="/events">
                <ArrowLeft className="mr-2 h-4 w-4" />
                {tc("back")}
              </Link>
            </Button>
            <Button onClick={handleOpenCreate}>
              <Plus className="mr-2 h-4 w-4" />
              {t("createConnection")}
            </Button>
          </div>
        }
      />

      {/* Connections table */}
      {connections.length === 0 ? (
        <Card>
          <CardContent className="flex flex-col items-center justify-center py-12">
            <p className="text-lg font-medium text-muted-foreground mb-2">
              {t("noConnections")}
            </p>
            <p className="text-sm text-muted-foreground mb-4">
              {t("noConnectionsDescription")}
            </p>
            <Button onClick={handleOpenCreate}>
              <Plus className="mr-2 h-4 w-4" />
              {t("createConnection")}
            </Button>
          </CardContent>
        </Card>
      ) : (
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{tc("name")}</TableHead>
                <TableHead>{tc("description")}</TableHead>
                <TableHead>{t("endpoints")}</TableHead>
                <TableHead>{t("provider")}</TableHead>
                <TableHead className="w-[100px] text-center">{tc("status")}</TableHead>
                <TableHead className="w-[120px]">{tc("actions")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {connections.map((conn) => (
                <TableRow key={conn.id}>
                  <TableCell className="font-medium">{conn.name}</TableCell>
                  <TableCell className="text-sm text-muted-foreground truncate max-w-[200px]">
                    {conn.description || "-"}
                  </TableCell>
                  <TableCell>
                    <code className="text-xs font-mono text-muted-foreground">
                      {conn.connection_type === "nats"
                        ? (conn.nats_urls || []).join(", ")
                        : (conn.brokers || []).join(", ")}
                    </code>
                  </TableCell>
                  <TableCell>
                    {conn.connection_type === "nats" ? (
                      <div className="flex items-center gap-1">
                        <Badge variant="outline" className="text-xs bg-purple-50 border-purple-300 text-purple-700">
                          NATS
                        </Badge>
                        {conn.nats_jetstream && (
                          <Badge variant="outline" className="text-xs">JetStream</Badge>
                        )}
                      </div>
                    ) : (
                      <Badge variant="outline" className="text-xs">
                        {conn.security_protocol}
                      </Badge>
                    )}
                  </TableCell>
                  <TableCell className="text-center">
                    {conn.is_active ? (
                      <Badge className="bg-emerald-600 hover:bg-emerald-700">{tc("active")}</Badge>
                    ) : (
                      <Badge variant="secondary">{tc("disabled")}</Badge>
                    )}
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center gap-1">
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7"
                        onClick={() => handleOpenEdit(conn)}
                      >
                        <Pencil className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7 text-destructive hover:text-destructive"
                        onClick={() => setDeleteTarget(conn)}
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}

      {/* Create / Edit dialog */}
      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent className="sm:max-w-[540px] max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editingId ? t("editConnection") : t("newConnection")}</DialogTitle>
            <DialogDescription>
              {editingId
                ? t("editConnectionDescription")
                : t("newConnectionDescription")}
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4 py-2">
            <div className="space-y-2">
              <Label htmlFor="conn-name">{tc("name")} *</Label>
              <Input
                id="conn-name"
                placeholder={t("namePlaceholder")}
                value={form.name}
                onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
              />
            </div>

            <div className="space-y-2">
              <Label htmlFor="conn-desc">{tc("description")}</Label>
              <Input
                id="conn-desc"
                placeholder={t("descriptionPlaceholder")}
                value={form.description}
                onChange={(e) => setForm((f) => ({ ...f, description: e.target.value }))}
              />
            </div>

            <div className="space-y-2">
              <Label>{t("connectionType")}</Label>
              <Select
                value={form.connection_type}
                onValueChange={(v) => setForm((f) => ({ ...f, connection_type: v as "kafka" | "nats" }))}
                disabled={!!editingId}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="kafka">Apache Kafka</SelectItem>
                  <SelectItem value="nats">NATS</SelectItem>
                </SelectContent>
              </Select>
            </div>

            {form.connection_type === "kafka" && (
              <>
                <div className="space-y-2">
                  <Label htmlFor="conn-brokers">{t("brokersLabel")} *</Label>
                  <Textarea
                    id="conn-brokers"
                    placeholder="broker1:9092, broker2:9092"
                    rows={2}
                    value={form.brokers}
                    onChange={(e) => setForm((f) => ({ ...f, brokers: e.target.value }))}
                  />
                </div>

                <div className="space-y-2">
                  <Label>{t("securityProtocol")}</Label>
                  <Select
                    value={form.security_protocol}
                    onValueChange={(v) => setForm((f) => ({ ...f, security_protocol: v }))}
                  >
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {SECURITY_PROTOCOLS.map((p) => (
                        <SelectItem key={p} value={p}>
                          {p}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  {form.security_protocol === "SASL_PLAINTEXT" && (
                    <p className="text-xs text-amber-600 dark:text-amber-500">{t("saslPlaintextWarning")}</p>
                  )}
                </div>

                {isSaslProtocol(form.security_protocol) && (
                  <>
                    <div className="space-y-2">
                      <Label>{t("saslMechanism")}</Label>
                      <Select
                        value={form.sasl_mechanism}
                        onValueChange={(v) => setForm((f) => ({ ...f, sasl_mechanism: v }))}
                      >
                        <SelectTrigger>
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {SASL_MECHANISMS.map((m) => (
                            <SelectItem key={m} value={m}>
                              {m}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>

                    <div className="grid grid-cols-2 gap-3">
                      <div className="space-y-2">
                        <Label htmlFor="conn-sasl-user">{t("saslUsername")}</Label>
                        <Input
                          id="conn-sasl-user"
                          value={form.sasl_username}
                          onChange={(e) => setForm((f) => ({ ...f, sasl_username: e.target.value }))}
                        />
                      </div>
                      <div className="space-y-2">
                        <Label htmlFor="conn-sasl-pass">{t("saslPassword")}</Label>
                        <Input
                          id="conn-sasl-pass"
                          type="password"
                          autoComplete="new-password"
                          placeholder={stored.sasl_password ? t("secretStored") : undefined}
                          value={form.sasl_password}
                          onChange={(e) => setForm((f) => ({ ...f, sasl_password: e.target.value }))}
                        />
                      </div>
                    </div>
                  </>
                )}
              </>
            )}

            {form.connection_type === "nats" && (
              <>
                <div className="space-y-2">
                  <Label htmlFor="conn-nats-urls">{t("natsUrlsLabel")} *</Label>
                  <Textarea
                    id="conn-nats-urls"
                    placeholder="nats://localhost:4222, nats://server2:4222"
                    rows={2}
                    value={form.nats_urls}
                    onChange={(e) => setForm((f) => ({ ...f, nats_urls: e.target.value }))}
                  />
                </div>

                <div className="space-y-2">
                  <Label htmlFor="conn-nats-auth">{t("natsAuth")}</Label>
                  <Select
                    value={form.nats_auth}
                    onValueChange={(v) => setForm((f) => ({ ...f, nats_auth: v as NatsAuth }))}
                  >
                    <SelectTrigger
                      id="conn-nats-auth"
                      aria-describedby={storedMethods.length > 1 ? "conn-nats-auth-warning" : undefined}
                    >
                      <SelectValue placeholder={t("natsAuthChoose")} />
                    </SelectTrigger>
                    <SelectContent>
                      {NATS_AUTH_METHODS.map((m) => (
                        <SelectItem key={m} value={m}>{t(`natsAuthMethods.${m}`)}</SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  {storedMethods.length > 1 && (
                    <p id="conn-nats-auth-warning" className="text-xs text-muted-foreground">
                      {t("natsAuthMultiple", { methods: storedMethods.map((m) => t(`natsAuthMethods.${m}`)).join(", ") })}
                    </p>
                  )}
                </div>

                {form.nats_auth === "token" && (
                  <div className="space-y-2">
                    <Label htmlFor="conn-nats-token">{t("natsToken")}</Label>
                    <Input
                      id="conn-nats-token"
                      type="password"
                      autoComplete="new-password"
                      placeholder={stored.nats_token ? t("secretStored") : undefined}
                      value={form.nats_token}
                      onChange={(e) => setForm((f) => ({ ...f, nats_token: e.target.value }))}
                    />
                  </div>
                )}

                {form.nats_auth === "nkey" && (
                  <div className="space-y-2">
                    <Label htmlFor="conn-nats-nkey">{t("natsNkeySeed")}</Label>
                    <Input
                      id="conn-nats-nkey"
                      type="password"
                      autoComplete="new-password"
                      placeholder={stored.nats_nkey_seed ? t("secretStored") : t("natsNkeySeedPlaceholder")}
                      value={form.nats_nkey_seed}
                      onChange={(e) => setForm((f) => ({ ...f, nats_nkey_seed: e.target.value }))}
                    />
                  </div>
                )}

                {form.nats_auth === "credentials" && (
                  <div className="space-y-2">
                    <Label htmlFor="conn-nats-creds">{t("natsCredentials")}</Label>
                    <Textarea
                      id="conn-nats-creds"
                      className="font-mono text-xs"
                      placeholder={stored.nats_credentials ? t("secretStored") : t("natsCredentialsPlaceholder")}
                      rows={6}
                      spellCheck={false}
                      autoComplete="off"
                      value={form.nats_credentials}
                      onChange={(e) => setForm((f) => ({ ...f, nats_credentials: e.target.value }))}
                    />
                    <p className="text-xs text-muted-foreground">{t("natsCredentialsHelp")}</p>
                  </div>
                )}

                <div className="grid grid-cols-2 gap-3">
                  <div className="flex items-center gap-3">
                    <Switch
                      id="conn-nats-jetstream"
                      checked={form.nats_jetstream}
                      onCheckedChange={(checked) => setForm((f) => ({ ...f, nats_jetstream: checked }))}
                    />
                    <Label htmlFor="conn-nats-jetstream" className="cursor-pointer">
                      {t("natsJetstream")}
                    </Label>
                  </div>
                  <div className="flex items-center gap-3">
                    <Switch
                      id="conn-nats-tls"
                      checked={form.nats_tls}
                      onCheckedChange={(checked) => setForm((f) => ({ ...f, nats_tls: checked }))}
                    />
                    <Label htmlFor="conn-nats-tls" className="cursor-pointer">
                      {t("natsTls")}
                    </Label>
                  </div>
                </div>

                {form.nats_jetstream && (
                  <div className="space-y-3 rounded-md border p-3">
                    <div className="flex items-center justify-between gap-4">
                      <div>
                        <Label htmlFor="conn-nats-stream" className="cursor-pointer">{t("natsStreamCustom")}</Label>
                        <p className="text-xs text-muted-foreground">{t("natsStreamHint")}</p>
                      </div>
                      <Switch
                        id="conn-nats-stream"
                        checked={form.nats_stream_custom}
                        onCheckedChange={(checked) => setForm((f) => ({ ...f, nats_stream_custom: checked }))}
                      />
                    </div>
                    {form.nats_stream_custom && (
                      <div className="grid grid-cols-2 gap-3">
                        <div className="space-y-2">
                          <Label>{t("natsStreamRetention")}</Label>
                          <Select
                            value={form.nats_stream_retention}
                            onValueChange={(v) => setForm((f) => ({ ...f, nats_stream_retention: v as ConnectionForm["nats_stream_retention"] }))}
                          >
                            <SelectTrigger aria-label={t("natsStreamRetention")}>
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              <SelectItem value="limits">{t("natsStreamRetentionLimits")}</SelectItem>
                              <SelectItem value="interest">{t("natsStreamRetentionInterest")}</SelectItem>
                            </SelectContent>
                          </Select>
                        </div>
                        <div className="space-y-2">
                          <Label>{t("natsStreamStorage")}</Label>
                          <Select
                            value={form.nats_stream_storage}
                            onValueChange={(v) => setForm((f) => ({ ...f, nats_stream_storage: v as ConnectionForm["nats_stream_storage"] }))}
                          >
                            <SelectTrigger aria-label={t("natsStreamStorage")}>
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              <SelectItem value="file">{t("natsStreamStorageFile")}</SelectItem>
                              <SelectItem value="memory">{t("natsStreamStorageMemory")}</SelectItem>
                            </SelectContent>
                          </Select>
                        </div>
                        <div className="space-y-2">
                          <Label htmlFor="conn-nats-replicas">{t("natsStreamReplicas")}</Label>
                          <Input
                            id="conn-nats-replicas"
                            type="number"
                            min={1}
                            max={5}
                            value={form.nats_stream_replicas}
                            onChange={(e) => setForm((f) => ({ ...f, nats_stream_replicas: e.target.value }))}
                          />
                        </div>
                        <div className="space-y-2">
                          <Label htmlFor="conn-nats-max-age">{t("natsStreamMaxAge")}</Label>
                          <Input
                            id="conn-nats-max-age"
                            type="number"
                            min={0}
                            step="any"
                            value={form.nats_stream_max_age_days}
                            onChange={(e) => setForm((f) => ({ ...f, nats_stream_max_age_days: e.target.value }))}
                          />
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </>
            )}

            {connectionUsesTLS(form) && (
              <div className="space-y-4 rounded-md border p-3">
                <p className="text-sm font-medium">{t("tlsSettings")}</p>
                <div className="space-y-2">
                  <Label htmlFor="conn-tls-ca">{t("tlsCaCert")}</Label>
                  <Textarea
                    id="conn-tls-ca"
                    className="font-mono text-xs"
                    placeholder="-----BEGIN CERTIFICATE-----"
                    rows={3}
                    value={form.tls_ca_cert}
                    onChange={(e) => setForm((f) => ({ ...f, tls_ca_cert: e.target.value }))}
                  />
                  <p className="text-xs text-muted-foreground">{t("tlsCaCertHint")}</p>
                </div>
                <div className="space-y-2">
                  <Label htmlFor="conn-tls-cert">{t("tlsClientCert")}</Label>
                  <Textarea
                    id="conn-tls-cert"
                    className="font-mono text-xs"
                    placeholder="-----BEGIN CERTIFICATE-----"
                    rows={3}
                    value={form.tls_client_cert}
                    onChange={(e) => setForm((f) => ({ ...f, tls_client_cert: e.target.value }))}
                  />
                  <p className="text-xs text-muted-foreground">{t("tlsClientCertHint")}</p>
                </div>
                {form.tls_client_cert.trim() !== "" && (
                  <div className="space-y-2">
                    <Label htmlFor="conn-tls-key">{t("tlsClientKey")}</Label>
                    <Textarea
                      id="conn-tls-key"
                      className="font-mono text-xs"
                      placeholder={stored.tls_client_key ? t("tlsClientKeyStored") : "-----BEGIN PRIVATE KEY-----"}
                      rows={3}
                      autoComplete="off"
                      spellCheck={false}
                      value={form.tls_client_key}
                      onChange={(e) => setForm((f) => ({ ...f, tls_client_key: e.target.value }))}
                    />
                  </div>
                )}
              </div>
            )}

            <div className="flex items-center gap-3">
              <Switch
                id="conn-active"
                checked={form.is_active}
                onCheckedChange={(checked) => setForm((f) => ({ ...f, is_active: checked }))}
              />
              <Label htmlFor="conn-active" className="cursor-pointer">
                {t("connectionActive")}
              </Label>
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDialogOpen(false)}>
              {tc("cancel")}
            </Button>
            <Button onClick={handleSave} disabled={saving}>
              {saving ? tc("saving") : editingId ? tc("save") : tc("create")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Delete confirmation */}
      <AlertDialog open={!!deleteTarget} onOpenChange={() => setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("deleteTitle")}</AlertDialogTitle>
            <AlertDialogDescription>
              {t("deleteConfirm", { name: deleteTarget?.name ?? "" })}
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
