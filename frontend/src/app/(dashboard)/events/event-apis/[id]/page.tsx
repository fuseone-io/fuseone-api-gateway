// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState, useCallback, use } from "react"
import { useTranslations } from "next-intl"
import { useRouter } from "next/navigation"
import {
  Zap, Save, Trash2, Rocket, CloudOff, ArrowLeft, ExternalLink,
  Webhook, Plus, Eye, Pencil, CheckCircle2, XCircle, Clock, BarChart3,
  Users, RefreshCw, RotateCcw, ChevronDown, ChevronRight, FileJson, Shield, ShieldCheck, ArrowRightLeft, AlertTriangle,
} from "lucide-react"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip"
import { useEnvironmentStore } from "@/stores/environment-store"
import { currentEnvironment, deployedEnvironments, deploymentIn, promotionTargets } from "@/lib/event-api-deployments"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { Switch } from "@/components/ui/switch"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from "@/components/ui/alert-dialog"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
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
import { useEventApiStore } from "@/stores/event-api-store"
import { useKafkaStore } from "@/stores/kafka-store"
import { useWebhookStore } from "@/stores/webhook-store"
import type { WebhookDelivery, WebhookSubscription } from "@/types/webhook"
import { WebhookDeliveryFields } from "@/components/events/webhook-delivery-fields"
import { EventApiPolicies } from "@/components/events/event-api-policies"
import type { Policies } from "@/lib/event-api-policies"
import { eventApiForm, eventApiChanges, refreshEventApiForm, type EventApiForm } from "@/lib/event-api-form"
import {
  DEFAULT_RETRY_POLICY, canRetryDelivery, formatBackoff, headersToRows, parseRetryPolicy, rowsToHeaders,
  type HeaderRow, webhookPayload,
} from "@/lib/webhook-form"
import type { EventApi, EventApiMetricsSummary, ConsumerGroupInfo, EventSchema, EventApiPermission } from "@/types/event-api"
import { api, ApiError } from "@/lib/api-client"
import { formatOrigins, parseOrigins } from "@/lib/websocket-origins"
import { toast } from "sonner"
import Link from "next/link"

export default function EventApiDetailPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = use(params)
  const t = useTranslations("eventApis")
  const tf = useTranslations("eventApis.form")
  const tp = useTranslations("eventApis.policies")
  const tc = useTranslations("common")
  const router = useRouter()

  const {
    currentEventApi, loading, deploying,
    fetchEventApi, updateEventApi, deleteEventApi,
    deployEventApi, undeployEventApi,
  } = useEventApiStore()
  const { connections, fetchConnections } = useKafkaStore()
  const { environments, activeEnvironmentId, fetchEnvironments } = useEnvironmentStore()

  const [name, setName] = useState("")
  const [description, setDescription] = useState("")
  const [slug, setSlug] = useState("")
  const [kafkaConnectionId, setKafkaConnectionId] = useState("")
  const [topicName, setTopicName] = useState("")
  const [contextPath, setContextPath] = useState("/events")
  const [consumerGroupPrefix, setConsumerGroupPrefix] = useState("fuseone-eg")
  const [autoOffsetReset, setAutoOffsetReset] = useState("latest")
  const [restProduce, setRestProduce] = useState(true)
  const [restConsume, setRestConsume] = useState(false)
  const [sseEnabled, setSseEnabled] = useState(true)
  const [websocketEnabled, setWebsocketEnabled] = useState(false)
  const [websocketPublish, setWebsocketPublish] = useState(false)
  const [websocketOrigins, setWebsocketOrigins] = useState("")
  const [webhookEnabled, setWebhookEnabled] = useState(false)
  const [schemaValidation, setSchemaValidation] = useState(false)
  const [plugins, setPlugins] = useState<Policies>({})
  const [saving, setSaving] = useState(false)

  // Webhook state
  const {
    webhooks, deliveries,
    fetchWebhooks, createWebhook, updateWebhook, deleteWebhook, fetchDeliveries,
  } = useWebhookStore()
  const [whDialogOpen, setWhDialogOpen] = useState(false)
  const [whEditing, setWhEditing] = useState<WebhookSubscription | null>(null)
  const [whUrl, setWhUrl] = useState("")
  const [whSecret, setWhSecret] = useState("")
  const [whDescription, setWhDescription] = useState("")
  const [whActive, setWhActive] = useState(true)
  const [whFilterExpression, setWhFilterExpression] = useState("")
  const [whCircuitThreshold, setWhCircuitThreshold] = useState(5)
  const [whHeaders, setWhHeaders] = useState<HeaderRow[]>([])
  const [whAttempts, setWhAttempts] = useState(String(DEFAULT_RETRY_POLICY.max_attempts))
  const [whBackoff, setWhBackoff] = useState(formatBackoff(DEFAULT_RETRY_POLICY.backoff_seconds))
  const [whOrdered, setWhOrdered] = useState(false)
  const [whDeliveriesOpen, setWhDeliveriesOpen] = useState<string | null>(null)

  // Metrics state
  const [metricsSummary, setMetricsSummary] = useState<EventApiMetricsSummary | null>(null)
  const [metricsLoading, setMetricsLoading] = useState(false)

  // Consumer groups state
  const [consumerGroups, setConsumerGroups] = useState<ConsumerGroupInfo[]>([])
  const [cgLoading, setCgLoading] = useState(false)
  const [cgExpanded, setCgExpanded] = useState<string | null>(null)
  const [cgDetail, setCgDetail] = useState<ConsumerGroupInfo | null>(null)
  const [cgDetailLoading, setCgDetailLoading] = useState(false)
  const [resetDialogOpen, setResetDialogOpen] = useState<string | null>(null)
  const [resetStrategy, setResetStrategy] = useState("latest")

  // Schema state
  const [schemas, setSchemas] = useState<EventSchema[]>([])
  const [schemasLoading, setSchemasLoading] = useState(false)
  const [schemaDialogOpen, setSchemaDialogOpen] = useState(false)
  const [schemaContent, setSchemaContent] = useState("")
  const [schemaDesc, setSchemaDesc] = useState("")

  // Permissions state
  const [permissions, setPermissions] = useState<EventApiPermission[]>([])
  const [permDialogOpen, setPermDialogOpen] = useState(false)
  const [editingPerm, setEditingPerm] = useState<EventApiPermission | null>(null)
  const [permConsumerName, setPermConsumerName] = useState("")
  const [permCanProduce, setPermCanProduce] = useState(false)
  const [permCanConsume, setPermCanConsume] = useState(false)
  const [permCanStream, setPermCanStream] = useState(false)

  useEffect(() => {
    fetchEventApi(id)
    fetchConnections()
  }, [id, fetchEventApi, fetchConnections])

  useEffect(() => {
    if (currentEventApi?.webhook_enabled) {
      fetchWebhooks(id)
    }
  }, [id, currentEventApi?.webhook_enabled, fetchWebhooks])

  const fetchMetricsSummary = useCallback(async () => {
    setMetricsLoading(true)
    try {
      const summary = await api.getEventApiMetricsSummary(id, "24h")
      setMetricsSummary(summary)
    } catch {
      // Silently fail — metrics are informational
    } finally {
      setMetricsLoading(false)
    }
  }, [id])

  const fetchConsumerGroups = useCallback(async () => {
    setCgLoading(true)
    try {
      const groups = await api.listConsumerGroups(id)
      setConsumerGroups(groups)
    } catch {
      // Silently fail
    } finally {
      setCgLoading(false)
    }
  }, [id])

  const fetchGroupDetail = useCallback(async (groupId: string) => {
    setCgDetailLoading(true)
    try {
      const detail = await api.describeConsumerGroup(id, groupId)
      setCgDetail(detail)
    } catch {
      setCgDetail(null)
    } finally {
      setCgDetailLoading(false)
    }
  }, [id])

  async function handleResetOffsets(groupId: string) {
    try {
      await api.resetConsumerGroupOffsets(id, groupId, resetStrategy)
      toast.success(t("offsetsReset"))
      setResetDialogOpen(null)
      fetchConsumerGroups()
    } catch {
      toast.error(t("offsetsResetFailed"))
    }
  }

  function handleExpandGroup(groupId: string) {
    if (cgExpanded === groupId) {
      setCgExpanded(null)
      setCgDetail(null)
    } else {
      setCgExpanded(groupId)
      fetchGroupDetail(groupId)
    }
  }

  const fetchSchemas = useCallback(async () => {
    setSchemasLoading(true)
    try {
      const data = await api.listSchemas(id)
      setSchemas(data)
    } catch {
      // Silently fail
    } finally {
      setSchemasLoading(false)
    }
  }, [id])

  const fetchPermissions = useCallback(async () => {
    try {
      const res = await api.listPermissions(id)
      setPermissions(res.data || [])
    } catch {}
  }, [id])

  useEffect(() => {
    fetchPermissions()
  }, [fetchPermissions])

  useEffect(() => {
    if (currentEventApi?.schema_validation) {
      fetchSchemas()
    }
  }, [currentEventApi?.schema_validation, fetchSchemas])

  async function handleCreateSchema() {
    let parsed: Record<string, unknown>
    try {
      parsed = JSON.parse(schemaContent)
    } catch {
      toast.error(t("schemaInvalidJson"))
      return
    }
    try {
      await api.createSchema(id, {
        schema_content: parsed,
        description: schemaDesc,
        is_active: true,
      })
      toast.success(t("schemaCreated"))
      setSchemaDialogOpen(false)
      setSchemaContent("")
      setSchemaDesc("")
      fetchSchemas()
    } catch {
      toast.error(t("schemaCreateFailed"))
    }
  }

  async function handleDeactivateSchema(version: number) {
    try {
      await api.deactivateSchema(id, version)
      toast.success(t("schemaDeactivated"))
      fetchSchemas()
    } catch {
      toast.error(t("schemaDeactivateFailed"))
    }
  }

  const openPermDialog = (perm?: EventApiPermission) => {
    if (perm) {
      setEditingPerm(perm)
      setPermConsumerName(perm.consumer_name)
      setPermCanProduce(perm.can_produce)
      setPermCanConsume(perm.can_consume)
      setPermCanStream(perm.can_stream)
    } else {
      setEditingPerm(null)
      setPermConsumerName("")
      setPermCanProduce(false)
      setPermCanConsume(false)
      setPermCanStream(false)
    }
    setPermDialogOpen(true)
  }

  const handlePermSave = async () => {
    try {
      await api.upsertPermission(id, {
        consumer_name: permConsumerName,
        can_produce: permCanProduce,
        can_consume: permCanConsume,
        can_stream: permCanStream,
      })
      toast.success(t("permissionSaved"))
      setPermDialogOpen(false)
      fetchPermissions()
    } catch {
      toast.error(t("permissionSaveFailed"))
    }
  }

  const handlePermDelete = async (permId: string) => {
    try {
      await api.deletePermission(id, permId)
      toast.success(t("permissionDeleted"))
      fetchPermissions()
    } catch {
      toast.error(t("permissionDeleteFailed"))
    }
  }

  useEffect(() => {
    if (environments.length === 0) fetchEnvironments()
  }, [environments.length, fetchEnvironments])

  useEffect(() => {
    if (currentEventApi?.status === "active") {
      fetchMetricsSummary()
      fetchConsumerGroups()
    }
  }, [currentEventApi?.status, fetchMetricsSummary, fetchConsumerGroups])

  // The settings in edit, as the update takes them.
  const form: EventApiForm = {
    name, description, slug,
    kafka_connection_id: kafkaConnectionId,
    topic_name: topicName,
    context_path: contextPath,
    consumer_group_prefix: consumerGroupPrefix,
    auto_offset_reset: autoOffsetReset,
    rest_produce: restProduce,
    rest_consume: restConsume,
    sse_enabled: sseEnabled,
    websocket_enabled: websocketEnabled,
    websocket_publish: websocketPublish,
    websocket_allowed_origins: parseOrigins(websocketOrigins),
    webhook_enabled: webhookEnabled,
    schema_validation: schemaValidation,
    plugins,
  }
  function loadForm(f: EventApiForm) {
    setName(f.name)
    setDescription(f.description)
    setSlug(f.slug)
    setKafkaConnectionId(f.kafka_connection_id)
    setTopicName(f.topic_name)
    setContextPath(f.context_path)
    setConsumerGroupPrefix(f.consumer_group_prefix)
    setAutoOffsetReset(f.auto_offset_reset)
    setRestProduce(f.rest_produce)
    setRestConsume(f.rest_consume)
    setSseEnabled(f.sse_enabled)
    setWebsocketEnabled(f.websocket_enabled)
    setWebsocketPublish(f.websocket_publish)
    setWebsocketOrigins(formatOrigins(f.websocket_allowed_origins))
    setWebhookEnabled(f.webhook_enabled)
    setSchemaValidation(f.schema_validation)
    setPlugins(f.plugins)
  }
  // A deployment can refresh settings we did not edit.
  const [loaded, setLoaded] = useState<EventApi | null>(null)
  if (currentEventApi && currentEventApi !== loaded) {
    setLoaded(currentEventApi)
    loadForm(refreshEventApiForm(currentEventApi, loaded, form))
  }
  const changes = loaded ? eventApiChanges(form, eventApiForm(loaded)) : {}

  async function handleSave() {
    if (!name.trim()) { toast.error(tf("nameRequired")); return }
    if (!slug.trim()) { toast.error(tf("slugRequired")); return }
    if (!topicName.trim()) { toast.error(tf("topicRequired")); return }

    setSaving(true)
    try {
      const saved = await updateEventApi(id, changes)
      // The form now holds what was saved.
      setLoaded(saved)
      loadForm(eventApiForm(saved))
      toast.success(tf("updated"))
    } catch (err) {
      toast.error(tf("saveFailed"), err instanceof ApiError && err.status === 400 ? { description: err.message } : undefined)
    } finally {
      setSaving(false)
    }
  }

  async function handleDeploy() {
    try {
      await deployEventApi(id)
      toast.success(t("deployed"))
    } catch (err) {
      toast.error(t("deployFailed"), { description: err instanceof Error ? err.message : undefined })
    }
  }

  async function handleUndeploy() {
    try {
      await undeployEventApi(id)
      toast.success(t("undeployed"))
    } catch (err) {
      toast.error(t("undeployFailed"), { description: err instanceof Error ? err.message : undefined })
    }
  }

  async function handlePromote(sourceId: string, targetId: string, targetName: string) {
    try {
      await api.createPromotion({ event_api_id: id, source_env_id: sourceId, target_env_id: targetId })
      toast.success(t("promotionRequested", { env: targetName }))
    } catch (err) {
      toast.error(t("promotionFailed"), { description: err instanceof Error ? err.message : undefined })
    }
  }

  async function handleDelete() {
    try {
      await deleteEventApi(id)
      toast.success(t("deleted"))
      router.push("/events/event-apis")
    } catch {
      toast.error(t("deleteFailed"))
    }
  }

  function openWhDialog(wh?: WebhookSubscription) {
    if (wh) {
      setWhEditing(wh)
      setWhUrl(wh.url)
      setWhSecret("")
      setWhDescription(wh.description)
      setWhActive(wh.is_active)
      setWhFilterExpression(wh.filter_expression || "")
      setWhCircuitThreshold(wh.circuit_breaker_threshold ?? 5)
      setWhHeaders(headersToRows(wh.headers))
      const policy = wh.retry_policy ?? DEFAULT_RETRY_POLICY
      setWhAttempts(String(policy.max_attempts ?? DEFAULT_RETRY_POLICY.max_attempts))
      setWhBackoff(formatBackoff(policy.backoff_seconds?.length ? policy.backoff_seconds : DEFAULT_RETRY_POLICY.backoff_seconds))
      setWhOrdered(wh.ordered ?? false)
    } else {
      setWhEditing(null)
      setWhUrl("")
      setWhSecret("")
      setWhDescription("")
      setWhActive(true)
      setWhFilterExpression("")
      setWhCircuitThreshold(5)
      setWhHeaders([])
      setWhAttempts(String(DEFAULT_RETRY_POLICY.max_attempts))
      setWhBackoff(formatBackoff(DEFAULT_RETRY_POLICY.backoff_seconds))
      setWhOrdered(false)
    }
    setWhDialogOpen(true)
  }

  async function handleWhSave() {
    if (!whUrl.trim()) { toast.error(t("webhookUrlRequired")); return }
    const headers = rowsToHeaders(whHeaders)
    if ("error" in headers) {
      toast.error(t(`webhookForm.${headers.error}`, { header: headers.header ?? "" }))
      return
    }
    const retry = parseRetryPolicy(whAttempts, whBackoff)
    if ("error" in retry) { toast.error(t(`webhookForm.${retry.error}`)); return }
    try {
      const payload = webhookPayload({
        url: whUrl, secret: whSecret, description: whDescription, is_active: whActive,
        filter_expression: whFilterExpression,
        circuit_breaker_threshold: whCircuitThreshold,
        headers: headers.headers,
        retry_policy: retry.policy,
        ordered: whOrdered,
      })
      if (whEditing) {
        await updateWebhook(id, whEditing.id, payload)
        toast.success(t("webhookUpdated"))
      } else {
        await createWebhook(id, payload)
        toast.success(t("webhookCreated"))
      }
      setWhDialogOpen(false)
    } catch {
      toast.error(t("webhookSaveFailed"))
    }
  }

  async function handleWhDelete(whId: string) {
    try {
      await deleteWebhook(id, whId)
      toast.success(t("webhookDeleted"))
    } catch {
      toast.error(t("webhookDeleteFailed"))
    }
  }

  async function handleViewDeliveries(whId: string) {
    setWhDeliveriesOpen(whId)
    await fetchDeliveries(id, whId)
  }

  if (loading || !currentEventApi) {
    return (
      <div className="space-y-6">
        <Skeleton className="h-9 w-64" />
        <Card>
          <CardContent className="p-6">
            <Skeleton className="h-60 w-full" />
          </CardContent>
        </Card>
      </div>
    )
  }

  const isActive = currentEventApi.status === "active"
  const environment = currentEnvironment(environments, activeEnvironmentId)
  const here = deploymentIn(currentEventApi.deployments, environment?.id)
  const deployedIn = deployedEnvironments(currentEventApi.deployments, environments)
  const targets = here ? promotionTargets(environments, environment?.id) : []
  // The selected deployment determines the routes. An unsaved edit or a
  // deploy elsewhere cannot add one here. The gateway can turn one off globally.
  const published = here?.snapshot
  const base = published && `${published.context_path.replace(/\/+$/, "")}/${published.slug}`
  const showProduce = published?.rest_produce && currentEventApi.rest_produce
  const showConsume = published?.rest_consume && currentEventApi.rest_consume
  const showSSE = published?.sse_enabled && currentEventApi.sse_enabled
  const showWS = published?.websocket_enabled && currentEventApi.websocket_enabled

  return (
    <div className="space-y-6">
      <PageHeader
        title={currentEventApi.name}
        description={currentEventApi.slug}
        icon={<Zap className="h-6 w-6" />}
        actions={
          <div className="flex gap-2">
            <Button variant="outline" asChild>
              <Link href="/events/event-apis">
                <ArrowLeft className="mr-2 h-4 w-4" />
                {tc("back")}
              </Link>
            </Button>
            {here && targets.length > 0 && environment && (
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="outline">
                    <ArrowRightLeft className="mr-2 h-4 w-4" />
                    {t("promote")}
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  {targets.map((target) => (
                    <DropdownMenuItem key={target.id} onClick={() => handlePromote(environment.id, target.id, target.name)}>
                      <span className="mr-2 h-2.5 w-2.5 shrink-0 rounded-full" style={{ backgroundColor: target.color }} />
                      {t("promoteTo", { env: target.name })}
                    </DropdownMenuItem>
                  ))}
                </DropdownMenuContent>
              </DropdownMenu>
            )}
            {here && (
              <Button variant="outline" onClick={handleUndeploy} disabled={deploying || saving}>
                <CloudOff className="mr-2 h-4 w-4" />
                {deploying ? t("undeploying") : t("undeploy")}
              </Button>
            )}
            <Button onClick={handleDeploy} disabled={deploying || saving}>
              <Rocket className="mr-2 h-4 w-4" />
              {deploying ? t("deploying") : here ? t("redeploy") : t("deploy")}
            </Button>
          </div>
        }
      />

      {/* Status banner */}
      <div className="flex items-center gap-3">
        {isActive ? (
          <Badge className="bg-emerald-600">
            <Rocket className="mr-1 h-3 w-3" />
            {tc("active")}
          </Badge>
        ) : (
          <Badge variant="secondary">
            <CloudOff className="mr-1 h-3 w-3" />
            Draft
          </Badge>
        )}
        {environment && (
          <span className="text-xs text-muted-foreground">
            {here
              ? t("deployedHere", { env: environment.name, date: new Date(here.deployed_at).toLocaleString() })
              : t("notDeployedHere", { env: environment.name })}
          </span>
        )}
        {environment && here?.outdated && (
          <span role="status" className="flex items-center gap-1 text-xs text-amber-600 dark:text-amber-500">
            <AlertTriangle className="h-3.5 w-3.5" />
            {tp("outdated", { env: environment.name })}
          </span>
        )}
        {deployedIn.length > 0 && environments.length > 1 && (
          <TooltipProvider delayDuration={200}>
            <div className="flex items-center gap-1" aria-label={t("deployedEnvironments")}>
              {deployedIn.map(({ env, deployment }) => (
                <Tooltip key={deployment.id}>
                  <TooltipTrigger asChild>
                    <span className="h-2.5 w-2.5 shrink-0 rounded-full ring-1 ring-border" style={{ backgroundColor: env.color }} />
                  </TooltipTrigger>
                  <TooltipContent side="bottom" className="text-xs">
                    <p className="font-medium">{env.name}</p>
                    <p className="text-muted-foreground">{new Date(deployment.deployed_at).toLocaleString()}</p>
                  </TooltipContent>
                </Tooltip>
              ))}
            </div>
          </TooltipProvider>
        )}
      </div>

      {/* Endpoints card (visible when deployed in this environment) */}
      {(showProduce || showConsume || showSSE || showWS) && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">{t("endpointsTitle")}</CardTitle>
            <CardDescription>{t("endpointsDescription")}</CardDescription>
          </CardHeader>
          <CardContent>
            <div className="space-y-2">
              {showProduce && (
                <div className="flex items-center gap-2">
                  <Badge variant="outline" className="font-mono text-xs w-16 justify-center">POST</Badge>
                  <code className="text-sm font-mono text-muted-foreground">
                    {base}/produce
                  </code>
                  <ExternalLink className="h-3 w-3 text-muted-foreground" />
                </div>
              )}
              {showConsume && (
                <div className="flex items-center gap-2">
                  <Badge variant="outline" className="font-mono text-xs w-16 justify-center">POST</Badge>
                  <code className="text-sm font-mono text-muted-foreground">
                    {base}/consume
                  </code>
                </div>
              )}
              {showSSE && (
                <div className="flex items-center gap-2">
                  <Badge variant="outline" className="font-mono text-xs w-16 justify-center">GET</Badge>
                  <code className="text-sm font-mono text-muted-foreground">
                    {base}/stream
                  </code>
                  <Badge variant="secondary" className="text-[10px]">SSE</Badge>
                </div>
              )}
              {showWS && (
                <div className="flex items-center gap-2">
                  <Badge variant="outline" className="font-mono text-xs w-16 justify-center">GET</Badge>
                  <code className="text-sm font-mono text-muted-foreground">
                    {base}/ws
                  </code>
                  <Badge variant="secondary" className="text-[10px]">WS</Badge>
                </div>
              )}
            </div>
          </CardContent>
        </Card>
      )}

      {/* Metrics section (only when active) */}
      {isActive && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base flex items-center gap-2">
              <BarChart3 className="h-4 w-4" />
              {t("metricsTitle")}
            </CardTitle>
            <CardDescription>{t("metricsDescription")}</CardDescription>
          </CardHeader>
          <CardContent>
            {metricsLoading ? (
              <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
                {Array.from({ length: 4 }).map((_, i) => (
                  <Skeleton key={i} className="h-24 w-full" />
                ))}
              </div>
            ) : !metricsSummary ? (
              <p className="text-sm text-muted-foreground text-center py-6">{t("metricsNoData")}</p>
            ) : (
              <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
                {/* Produce */}
                <div className="rounded-lg border p-4 space-y-1">
                  <p className="text-xs font-medium text-muted-foreground">{t("metricsProduceTotal")}</p>
                  <p className="text-2xl font-bold">{metricsSummary.produce_total.toLocaleString()}</p>
                  <div className="flex items-center gap-3 text-xs text-muted-foreground">
                    <span>{t("metricsProduceErrors")}: {metricsSummary.produce_errors.toLocaleString()}</span>
                    <span>{t("metricsProduceLatency")}: {metricsSummary.produce_latency_avg.toFixed(1)}ms</span>
                  </div>
                </div>
                {/* Consume */}
                <div className="rounded-lg border p-4 space-y-1">
                  <p className="text-xs font-medium text-muted-foreground">{t("metricsConsumeTotal")}</p>
                  <p className="text-2xl font-bold">{metricsSummary.consume_total.toLocaleString()}</p>
                  <div className="flex items-center gap-3 text-xs text-muted-foreground">
                    <span>{t("metricsConsumeMessages")}: {metricsSummary.consume_messages.toLocaleString()}</span>
                  </div>
                </div>
                {/* Connections */}
                <div className="rounded-lg border p-4 space-y-1">
                  <p className="text-xs font-medium text-muted-foreground">{t("metricsSseConnections")}</p>
                  <p className="text-2xl font-bold">{metricsSummary.sse_connections.toLocaleString()}</p>
                  <div className="flex items-center gap-3 text-xs text-muted-foreground">
                    <span>{t("metricsWsConnections")}: {metricsSummary.ws_connections.toLocaleString()}</span>
                  </div>
                </div>
                {/* Webhook */}
                <div className="rounded-lg border p-4 space-y-1">
                  <p className="text-xs font-medium text-muted-foreground">{t("metricsWebhookTotal")}</p>
                  <p className="text-2xl font-bold">{metricsSummary.webhook_total.toLocaleString()}</p>
                  <div className="flex items-center gap-3 text-xs text-muted-foreground">
                    <span>{t("metricsWebhookSuccess")}: {metricsSummary.webhook_success.toLocaleString()}</span>
                    <span>{t("metricsWebhookFailed")}: {metricsSummary.webhook_failed.toLocaleString()}</span>
                  </div>
                </div>
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {/* Consumer Groups (only when active) */}
      {isActive && (
        <Card>
          <CardHeader className="flex flex-row items-center justify-between">
            <div>
              <CardTitle className="text-base flex items-center gap-2">
                <Users className="h-4 w-4" />
                {t("consumerGroupsTitle")}
              </CardTitle>
              <CardDescription>{t("consumerGroupsDescription")}</CardDescription>
            </div>
            <Button variant="outline" size="sm" onClick={fetchConsumerGroups} disabled={cgLoading}>
              <RefreshCw className={`mr-2 h-4 w-4 ${cgLoading ? "animate-spin" : ""}`} />
              {t("refreshConsumerGroups")}
            </Button>
          </CardHeader>
          <CardContent>
            {cgLoading && consumerGroups.length === 0 ? (
              <div className="space-y-2">
                {Array.from({ length: 3 }).map((_, i) => (
                  <Skeleton key={i} className="h-12 w-full" />
                ))}
              </div>
            ) : consumerGroups.length === 0 ? (
              <p className="text-sm text-muted-foreground text-center py-6">{t("noConsumerGroups")}</p>
            ) : (
              <div className="space-y-2">
                {consumerGroups.map((group) => (
                  <div key={group.group_id} className="rounded-lg border">
                    <div
                      className="flex items-center justify-between p-3 cursor-pointer hover:bg-muted/50"
                      onClick={() => handleExpandGroup(group.group_id)}
                    >
                      <div className="flex items-center gap-3">
                        {cgExpanded === group.group_id ? (
                          <ChevronDown className="h-4 w-4 text-muted-foreground" />
                        ) : (
                          <ChevronRight className="h-4 w-4 text-muted-foreground" />
                        )}
                        <span className="font-mono text-sm">{group.group_id}</span>
                        <Badge variant={group.state === "Stable" ? "default" : "secondary"} className="text-xs">
                          {group.state}
                        </Badge>
                      </div>
                      <div className="flex items-center gap-4 text-sm text-muted-foreground">
                        <span>{t("members")}: {group.members}</span>
                        <span className={group.total_lag > 0 ? "text-amber-600 font-medium" : ""}>
                          {t("lag")}: {group.total_lag.toLocaleString()}
                        </span>
                        <AlertDialog open={resetDialogOpen === group.group_id} onOpenChange={(open) => setResetDialogOpen(open ? group.group_id : null)}>
                          <AlertDialogTrigger asChild>
                            <Button
                              variant="ghost"
                              size="icon"
                              onClick={(e) => { e.stopPropagation(); setResetDialogOpen(group.group_id) }}
                              title={t("resetOffsets")}
                            >
                              <RotateCcw className="h-4 w-4" />
                            </Button>
                          </AlertDialogTrigger>
                          <AlertDialogContent>
                            <AlertDialogHeader>
                              <AlertDialogTitle>{t("resetOffsets")}</AlertDialogTitle>
                              <AlertDialogDescription>
                                {t("resetOffsetsConfirm", { groupId: group.group_id })}
                              </AlertDialogDescription>
                            </AlertDialogHeader>
                            <div className="space-y-2 py-2">
                              <Label>{t("resetStrategy")}</Label>
                              <Select value={resetStrategy} onValueChange={setResetStrategy}>
                                <SelectTrigger>
                                  <SelectValue />
                                </SelectTrigger>
                                <SelectContent>
                                  <SelectItem value="latest">{t("resetToLatest")}</SelectItem>
                                  <SelectItem value="earliest">{t("resetToEarliest")}</SelectItem>
                                </SelectContent>
                              </Select>
                            </div>
                            <AlertDialogFooter>
                              <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
                              <AlertDialogAction onClick={() => handleResetOffsets(group.group_id)}>
                                {t("resetOffsets")}
                              </AlertDialogAction>
                            </AlertDialogFooter>
                          </AlertDialogContent>
                        </AlertDialog>
                      </div>
                    </div>

                    {/* Expanded partition details */}
                    {cgExpanded === group.group_id && (
                      <div className="border-t px-3 py-2">
                        {cgDetailLoading ? (
                          <div className="space-y-2 py-2">
                            {Array.from({ length: 3 }).map((_, i) => (
                              <Skeleton key={i} className="h-8 w-full" />
                            ))}
                          </div>
                        ) : cgDetail?.partitions && cgDetail.partitions.length > 0 ? (
                          <Table>
                            <TableHeader>
                              <TableRow>
                                <TableHead className="w-[80px]">{t("partition")}</TableHead>
                                <TableHead>{t("currentOffset")}</TableHead>
                                <TableHead>{t("logEndOffset")}</TableHead>
                                <TableHead>{t("lag")}</TableHead>
                                <TableHead>{t("memberId")}</TableHead>
                              </TableRow>
                            </TableHeader>
                            <TableBody>
                              {cgDetail.partitions.map((p) => (
                                <TableRow key={p.partition}>
                                  <TableCell className="font-mono text-xs">{p.partition}</TableCell>
                                  <TableCell className="font-mono text-xs">{p.current_offset.toLocaleString()}</TableCell>
                                  <TableCell className="font-mono text-xs">{p.log_end_offset.toLocaleString()}</TableCell>
                                  <TableCell className={`font-mono text-xs ${p.lag > 0 ? "text-amber-600 font-medium" : ""}`}>
                                    {p.lag.toLocaleString()}
                                  </TableCell>
                                  <TableCell className="font-mono text-xs truncate max-w-[200px]">
                                    {p.member_id || "—"}
                                  </TableCell>
                                </TableRow>
                              ))}
                            </TableBody>
                          </Table>
                        ) : (
                          <p className="text-sm text-muted-foreground text-center py-4">{t("noConsumerGroups")}</p>
                        )}
                      </div>
                    )}
                  </div>
                ))}
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {/* Form */}
      <fieldset disabled={saving} className="grid min-w-0 gap-6 md:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle className="text-base">{tf("editTitle")}</CardTitle>
            <CardDescription>{tf("editDescription")}</CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            <div className="space-y-2">
              <Label>{tc("name")}</Label>
              <Input value={name} onChange={(e) => setName(e.target.value)} placeholder={tf("namePlaceholder")} />
            </div>
            <div className="space-y-2">
              <Label>{tc("description")}</Label>
              <Textarea value={description} onChange={(e) => setDescription(e.target.value)} placeholder={tf("descriptionPlaceholder")} rows={2} />
            </div>
            <div className="space-y-2">
              <Label>{tf("slugLabel")}</Label>
              <Input value={slug} onChange={(e) => setSlug(e.target.value)} placeholder={tf("slugPlaceholder")} />
              <p className="text-xs text-muted-foreground">{tf("slugHelp")}</p>
            </div>
            <div className="space-y-2">
              <Label>{tf("kafkaConnection")}</Label>
              <Select value={kafkaConnectionId} onValueChange={setKafkaConnectionId}>
                <SelectTrigger>
                  <SelectValue placeholder={tf("selectConnection")} />
                </SelectTrigger>
                <SelectContent>
                  {connections.map((conn) => (
                    <SelectItem key={conn.id} value={conn.id}>{conn.name}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-2">
              <Label>{tf("topicNameLabel")}</Label>
              <Input value={topicName} onChange={(e) => setTopicName(e.target.value)} placeholder={tf("topicNamePlaceholder")} />
            </div>
            <div className="grid grid-cols-2 gap-4">
              <div className="space-y-2">
                <Label>{tf("contextPathLabel")}</Label>
                <Input value={contextPath} onChange={(e) => setContextPath(e.target.value)} placeholder={tf("contextPathPlaceholder")} />
              </div>
              <div className="space-y-2">
                <Label>{tf("autoOffsetLabel")}</Label>
                <Select value={autoOffsetReset} onValueChange={setAutoOffsetReset}>
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="latest">latest</SelectItem>
                    <SelectItem value="earliest">earliest</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </div>
            <div className="space-y-2">
              <Label>{tf("consumerGroupLabel")}</Label>
              <Input value={consumerGroupPrefix} onChange={(e) => setConsumerGroupPrefix(e.target.value)} placeholder={tf("consumerGroupPlaceholder")} />
            </div>
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="text-base">{t("protocols")}</CardTitle>
          </CardHeader>
          <CardContent className="space-y-6">
            <div className="flex items-center justify-between">
              <div>
                <p className="text-sm font-medium">{tf("restProduce")}</p>
                <p className="text-xs text-muted-foreground">{tf("restProduceDesc")}</p>
              </div>
              <Switch checked={restProduce} onCheckedChange={setRestProduce} />
            </div>
            <div className="flex items-center justify-between">
              <div>
                <p className="text-sm font-medium">{tf("restConsume")}</p>
                <p className="text-xs text-muted-foreground">{tf("restConsumeDesc")}</p>
              </div>
              <Switch checked={restConsume} onCheckedChange={setRestConsume} />
            </div>
            <div className="flex items-center justify-between">
              <div>
                <p className="text-sm font-medium">{tf("sseEnabled")}</p>
                <p className="text-xs text-muted-foreground">{tf("sseEnabledDesc")}</p>
              </div>
              <Switch checked={sseEnabled} onCheckedChange={setSseEnabled} />
            </div>
            <div className="flex items-center justify-between">
              <div>
                <p className="text-sm font-medium">{tf("websocketEnabled")}</p>
                <p className="text-xs text-muted-foreground">{tf("websocketEnabledDesc")}</p>
              </div>
              <Switch checked={websocketEnabled} onCheckedChange={setWebsocketEnabled} />
            </div>
            {websocketEnabled && (
              <div className="ml-4 space-y-4 border-l pl-4">
                <div className="flex items-center justify-between">
                  <div>
                    <p className="text-sm font-medium">{tf("websocketPublish")}</p>
                    <p className="text-xs text-muted-foreground">{tf("websocketPublishDesc")}</p>
                  </div>
                  <Switch checked={websocketPublish} onCheckedChange={setWebsocketPublish} />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="websocket-origins">{tf("websocketOrigins")}</Label>
                  <Textarea
                    id="websocket-origins"
                    value={websocketOrigins}
                    onChange={(e) => setWebsocketOrigins(e.target.value)}
                    placeholder={tf("websocketOriginsPlaceholder")}
                    rows={3}
                    className="font-mono text-sm"
                  />
                  <p className="text-xs text-muted-foreground">{tf("websocketOriginsDesc")}</p>
                </div>
              </div>
            )}
            <div className="flex items-center justify-between">
              <div>
                <p className="text-sm font-medium">{tf("webhookEnabled")}</p>
                <p className="text-xs text-muted-foreground">{tf("webhookEnabledDesc")}</p>
              </div>
              <Switch checked={webhookEnabled} onCheckedChange={setWebhookEnabled} />
            </div>
            <div className="flex items-center justify-between">
              <div>
                <p className="text-sm font-medium">{t("schemaValidation")}</p>
                <p className="text-xs text-muted-foreground">{t("schemaValidationDesc")}</p>
              </div>
              <Switch checked={schemaValidation} onCheckedChange={setSchemaValidation} />
            </div>
          </CardContent>
        </Card>
      </fieldset>

      {/* Policies: plugins on the Event API's routes */}
      <Card>
        <CardHeader>
          <CardTitle className="text-base flex items-center gap-2">
            <ShieldCheck className="h-4 w-4" />
            {tp("title")}
          </CardTitle>
          <CardDescription>{tp("description")}</CardDescription>
        </CardHeader>
        <CardContent className="space-y-3">
          <EventApiPolicies value={plugins} onChange={setPlugins} disabled={saving} />
          {changes.plugins && (
            <p role="status" className="text-xs text-amber-600 dark:text-amber-500">{tp("unsaved")}</p>
          )}
        </CardContent>
      </Card>

      {/* Webhooks section */}
      {webhookEnabled && (
        <Card>
          <CardHeader className="flex flex-row items-center justify-between">
            <div>
              <CardTitle className="text-base flex items-center gap-2">
                <Webhook className="h-4 w-4" />
                {t("webhooksTitle")}
              </CardTitle>
              <CardDescription>{t("webhooksDescription")}</CardDescription>
            </div>
            <Button size="sm" onClick={() => openWhDialog()}>
              <Plus className="mr-2 h-4 w-4" />
              {t("addWebhook")}
            </Button>
          </CardHeader>
          <CardContent>
            {webhooks.length === 0 ? (
              <p className="text-sm text-muted-foreground text-center py-6">{t("noWebhooks")}</p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>URL</TableHead>
                    <TableHead>{tc("description")}</TableHead>
                    <TableHead>{tc("status")}</TableHead>
                    <TableHead className="w-[140px]">{tc("actions")}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {webhooks.map((wh) => (
                    <TableRow key={wh.id}>
                      <TableCell className="font-mono text-xs max-w-[300px] truncate">{wh.url}</TableCell>
                      <TableCell className="text-sm">{wh.description || "—"}</TableCell>
                      <TableCell>
                        <div className="flex items-center gap-2 flex-wrap">
                          {wh.is_active ? (
                            <Badge className="bg-emerald-600">{tc("active")}</Badge>
                          ) : (
                            <Badge variant="secondary">{t("inactive")}</Badge>
                          )}
                          {wh.circuit_status === "closed" && (
                            <Badge className="bg-emerald-600">{t("circuitClosed")}</Badge>
                          )}
                          {wh.circuit_status === "open" && (
                            <Badge variant="destructive">{t("circuitOpen")}</Badge>
                          )}
                          {wh.circuit_status === "half-open" && (
                            <Badge className="bg-amber-500 text-white">{t("circuitHalfOpen")}</Badge>
                          )}
                          {wh.consecutive_failures > 0 && (
                            <span className="text-xs text-destructive font-medium">
                              {wh.consecutive_failures} {t("consecutiveFailures")}
                            </span>
                          )}
                        </div>
                      </TableCell>
                      <TableCell>
                        <div className="flex gap-1">
                          {wh.circuit_status !== "closed" && (
                            <Button
                              variant="ghost"
                              size="icon"
                              onClick={async () => {
                                try {
                                  await api.resetWebhookCircuitBreaker(id, wh.id)
                                  toast.success(t("circuitBreakerReset"))
                                  fetchWebhooks(id)
                                } catch {
                                  toast.error(t("circuitBreakerResetFailed"))
                                }
                              }}
                              title={t("resetCircuitBreaker")}
                            >
                              <RotateCcw className="h-4 w-4" />
                            </Button>
                          )}
                          <Button variant="ghost" size="icon" onClick={() => handleViewDeliveries(wh.id)} title={t("viewDeliveries")}>
                            <Eye className="h-4 w-4" />
                          </Button>
                          <Button variant="ghost" size="icon" onClick={() => openWhDialog(wh)}>
                            <Pencil className="h-4 w-4" />
                          </Button>
                          <Button variant="ghost" size="icon" onClick={() => handleWhDelete(wh.id)}>
                            <Trash2 className="h-4 w-4 text-destructive" />
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </CardContent>
        </Card>
      )}

      {/* Webhook create/edit dialog */}
      <Dialog open={whDialogOpen} onOpenChange={setWhDialogOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{whEditing ? t("editWebhook") : t("addWebhook")}</DialogTitle>
            <DialogDescription>{t("webhookDialogDesc")}</DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <Label>URL</Label>
              <Input value={whUrl} onChange={(e) => setWhUrl(e.target.value)} placeholder="https://example.com/webhook" />
            </div>
            <div className="space-y-2">
              <Label>Secret (HMAC-SHA256)</Label>
              <Input value={whSecret} onChange={(e) => setWhSecret(e.target.value)} placeholder={whEditing?.secret_set ? t("webhookSecretStored") : t("webhookSecretPlaceholder")} type="password" autoComplete="new-password" />
              <p className="text-xs text-muted-foreground">{t("webhookSecretHelp")}</p>
            </div>
            <div className="space-y-2">
              <Label>{tc("description")}</Label>
              <Input value={whDescription} onChange={(e) => setWhDescription(e.target.value)} placeholder={t("webhookDescPlaceholder")} />
            </div>
            <div className="space-y-2">
              <Label>{t("filterExpression")}</Label>
              <Input
                value={whFilterExpression}
                onChange={(e) => setWhFilterExpression(e.target.value)}
                placeholder={t("filterExpressionPlaceholder")}
              />
              <p className="text-xs text-muted-foreground">{t("filterExpressionHelp")}</p>
            </div>
            <div className="space-y-2">
              <Label>{t("circuitBreakerThreshold")}</Label>
              <Input
                type="number"
                min={1}
                value={whCircuitThreshold}
                onChange={(e) => setWhCircuitThreshold(Number(e.target.value) || 5)}
              />
              <p className="text-xs text-muted-foreground">{t("circuitBreakerThresholdHelp")}</p>
            </div>
            <WebhookDeliveryFields
              headers={whHeaders}
              onHeadersChange={setWhHeaders}
              attempts={whAttempts}
              onAttemptsChange={setWhAttempts}
              backoff={whBackoff}
              onBackoffChange={setWhBackoff}
              ordered={whOrdered}
              onOrderedChange={setWhOrdered}
            />
            <div className="flex items-center justify-between">
              <Label>{tc("active")}</Label>
              <Switch checked={whActive} onCheckedChange={setWhActive} />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setWhDialogOpen(false)}>{tc("cancel")}</Button>
            <Button onClick={handleWhSave}>{tc("save")}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Deliveries dialog */}
      <Dialog open={!!whDeliveriesOpen} onOpenChange={() => setWhDeliveriesOpen(null)}>
        <DialogContent className="max-w-2xl">
          <DialogHeader>
            <DialogTitle>{t("deliveriesTitle")}</DialogTitle>
            <DialogDescription>{t("deliveriesDescription")}</DialogDescription>
          </DialogHeader>
          <div className="max-h-[400px] overflow-y-auto">
            {deliveries.length === 0 ? (
              <p className="text-sm text-muted-foreground text-center py-6">{t("noDeliveries")}</p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{tc("status")}</TableHead>
                    <TableHead>Offset</TableHead>
                    <TableHead>HTTP</TableHead>
                    <TableHead>{t("attempts")}</TableHead>
                    <TableHead>{tc("createdAt")}</TableHead>
                    <TableHead className="w-[80px]">{tc("actions")}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {deliveries.map((d) => (
                    <TableRow key={d.id}>
                      <TableCell>
                        {d.status === "success" && <Badge className="bg-emerald-600"><CheckCircle2 className="mr-1 h-3 w-3" />{tc("success")}</Badge>}
                        {d.status === "failed" && <Badge variant="destructive"><XCircle className="mr-1 h-3 w-3" />{t("failed")}</Badge>}
                        {d.status === "pending" && <Badge variant="secondary"><Clock className="mr-1 h-3 w-3" />{t("pending")}</Badge>}
                        {d.status === "skipped" && <Badge variant="outline">{t("webhookForm.skipped")}</Badge>}
                        <DeliveryDetail delivery={d} />
                      </TableCell>
                      <TableCell className="font-mono text-xs">{d.kafka_partition}:{d.kafka_offset}</TableCell>
                      <TableCell className="font-mono text-xs">{d.last_status_code || "—"}</TableCell>
                      <TableCell>{d.attempts}</TableCell>
                      <TableCell className="text-xs">{new Date(d.created_at).toLocaleString()}</TableCell>
                      <TableCell>
                        {canRetryDelivery(d) && whDeliveriesOpen && (
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={async () => {
                              try {
                                await api.retryWebhookDelivery(id, whDeliveriesOpen, d.id)
                                toast.success(t("deliveryRetried"))
                                fetchDeliveries(id, whDeliveriesOpen)
                              } catch {
                                toast.error(t("deliveryRetryFailed"))
                              }
                            }}
                          >
                            <RefreshCw className="mr-1 h-3 w-3" />
                            {t("retryDelivery")}
                          </Button>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </div>
        </DialogContent>
      </Dialog>

      {/* Schemas section */}
      {schemaValidation && (
        <Card>
          <CardHeader className="flex flex-row items-center justify-between">
            <div>
              <CardTitle className="text-base flex items-center gap-2">
                <FileJson className="h-4 w-4" />
                {t("schemaTitle")}
              </CardTitle>
              <CardDescription>{t("schemaDescription")}</CardDescription>
            </div>
            <Button size="sm" onClick={() => setSchemaDialogOpen(true)}>
              <Plus className="mr-2 h-4 w-4" />
              {t("addSchema")}
            </Button>
          </CardHeader>
          <CardContent>
            {schemasLoading && schemas.length === 0 ? (
              <div className="space-y-2">
                {Array.from({ length: 3 }).map((_, i) => (
                  <Skeleton key={i} className="h-12 w-full" />
                ))}
              </div>
            ) : schemas.length === 0 ? (
              <p className="text-sm text-muted-foreground text-center py-6">{t("noSchemas")}</p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t("schemaVersion")}</TableHead>
                    <TableHead>{tc("description")}</TableHead>
                    <TableHead>{tc("status")}</TableHead>
                    <TableHead>{tc("createdAt")}</TableHead>
                    <TableHead className="w-[100px]">{tc("actions")}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {schemas.map((schema) => (
                    <TableRow key={schema.id}>
                      <TableCell className="font-mono text-sm">v{schema.version}</TableCell>
                      <TableCell className="text-sm">{schema.description || "—"}</TableCell>
                      <TableCell>
                        {schema.is_active ? (
                          <Badge className="bg-emerald-600">{t("schemaActive")}</Badge>
                        ) : (
                          <Badge variant="secondary">{t("schemaInactive")}</Badge>
                        )}
                      </TableCell>
                      <TableCell className="text-xs">{new Date(schema.created_at).toLocaleString()}</TableCell>
                      <TableCell>
                        {schema.is_active && (
                          <Button variant="ghost" size="sm" onClick={() => handleDeactivateSchema(schema.version)}>
                            <XCircle className="mr-1 h-4 w-4" />
                            {t("schemaInactive")}
                          </Button>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </CardContent>
        </Card>
      )}

      {/* Schema create dialog */}
      <Dialog open={schemaDialogOpen} onOpenChange={setSchemaDialogOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t("schemaDialogTitle")}</DialogTitle>
            <DialogDescription>{t("schemaDialogDesc")}</DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <Label>{t("schemaContentLabel")}</Label>
              <Textarea
                value={schemaContent}
                onChange={(e) => setSchemaContent(e.target.value)}
                placeholder={t("schemaContentPlaceholder")}
                rows={10}
                className="font-mono text-sm"
              />
            </div>
            <div className="space-y-2">
              <Label>{t("schemaDescriptionLabel")}</Label>
              <Input
                value={schemaDesc}
                onChange={(e) => setSchemaDesc(e.target.value)}
                placeholder={t("schemaDescriptionPlaceholder")}
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setSchemaDialogOpen(false)}>{tc("cancel")}</Button>
            <Button onClick={handleCreateSchema}>{tc("create")}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Access Control section */}
      <Card>
        <CardHeader className="flex flex-row items-center justify-between">
          <div>
            <CardTitle className="text-base flex items-center gap-2">
              <Shield className="h-4 w-4" />
              {t("accessControlTitle")}
            </CardTitle>
            <CardDescription>{t("accessControlDescription")}</CardDescription>
          </div>
          <Button size="sm" onClick={() => openPermDialog()}>
            <Plus className="mr-2 h-4 w-4" />
            {t("addPermission")}
          </Button>
        </CardHeader>
        <CardContent>
          {permissions.length === 0 ? (
            <p className="text-sm text-muted-foreground text-center py-6">{t("noPermissions")}</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("consumerName")}</TableHead>
                  <TableHead>{t("produce")}</TableHead>
                  <TableHead>{t("consume")}</TableHead>
                  <TableHead>{t("stream")}</TableHead>
                  <TableHead className="w-[100px]">{tc("actions")}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {permissions.map((perm) => (
                  <TableRow key={perm.id}>
                    <TableCell className="font-mono text-sm">{perm.consumer_name}</TableCell>
                    <TableCell>
                      {perm.can_produce ? (
                        <Badge className="bg-emerald-600">{tc("yes")}</Badge>
                      ) : (
                        <Badge variant="secondary">{tc("no")}</Badge>
                      )}
                    </TableCell>
                    <TableCell>
                      {perm.can_consume ? (
                        <Badge className="bg-emerald-600">{tc("yes")}</Badge>
                      ) : (
                        <Badge variant="secondary">{tc("no")}</Badge>
                      )}
                    </TableCell>
                    <TableCell>
                      {perm.can_stream ? (
                        <Badge className="bg-emerald-600">{tc("yes")}</Badge>
                      ) : (
                        <Badge variant="secondary">{tc("no")}</Badge>
                      )}
                    </TableCell>
                    <TableCell>
                      <div className="flex gap-1">
                        <Button variant="ghost" size="icon" onClick={() => openPermDialog(perm)}>
                          <Pencil className="h-4 w-4" />
                        </Button>
                        <Button variant="ghost" size="icon" onClick={() => handlePermDelete(perm.id)}>
                          <Trash2 className="h-4 w-4 text-destructive" />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {/* Permission create/edit dialog */}
      <Dialog open={permDialogOpen} onOpenChange={setPermDialogOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{editingPerm ? t("editPermission") : t("addPermission")}</DialogTitle>
            <DialogDescription>{t("permissionDialogDesc")}</DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <Label>{t("consumerName")}</Label>
              <Input
                value={permConsumerName}
                onChange={(e) => setPermConsumerName(e.target.value)}
                placeholder={t("consumerNamePlaceholder")}
                disabled={!!editingPerm}
              />
            </div>
            <div className="flex items-center justify-between">
              <Label>{t("canProduce")}</Label>
              <Switch checked={permCanProduce} onCheckedChange={setPermCanProduce} />
            </div>
            <div className="flex items-center justify-between">
              <Label>{t("canConsume")}</Label>
              <Switch checked={permCanConsume} onCheckedChange={setPermCanConsume} />
            </div>
            <div className="flex items-center justify-between">
              <Label>{t("canStream")}</Label>
              <Switch checked={permCanStream} onCheckedChange={setPermCanStream} />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setPermDialogOpen(false)}>{tc("cancel")}</Button>
            <Button onClick={handlePermSave}>{tc("save")}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Actions */}
      <div className="flex items-center justify-between">
        <AlertDialog>
          <AlertDialogTrigger asChild>
            <Button variant="destructive" size="sm">
              <Trash2 className="mr-2 h-4 w-4" />
              {tc("delete")}
            </Button>
          </AlertDialogTrigger>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>{t("deleteTitle")}</AlertDialogTitle>
              <AlertDialogDescription>
                {t("deleteConfirm", { name: currentEventApi.name })}
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
              <AlertDialogAction onClick={handleDelete}>{tc("delete")}</AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>

        {Object.keys(changes).some((key) => key !== "plugins") && (
          <p role="status" className="text-xs text-amber-600 dark:text-amber-500">{t("unsavedSettings")}</p>
        )}
        <Button onClick={handleSave} disabled={saving || deploying}>
          <Save className="mr-2 h-4 w-4" />
          {saving ? tc("saving") : tc("save")}
        </Button>
      </div>
    </div>
  )
}

const DELIVERY_REASONS = new Set(["subscription_inactive", "circuit_open", "no_payload"])

// DeliveryDetail says why a delivery was skipped or failed.
function DeliveryDetail({ delivery }: { delivery: WebhookDelivery }) {
  const t = useTranslations("eventApis.webhookForm")
  const reason = delivery.reason && DELIVERY_REASONS.has(delivery.reason) ? t(`reason_${delivery.reason}`) : null
  const text = reason ?? (delivery.status === "failed" || delivery.status === "pending" ? delivery.last_error : null)
  if (!text) return null
  return <p className="mt-1 max-w-[220px] truncate text-xs text-muted-foreground" title={text}>{text}</p>
}
