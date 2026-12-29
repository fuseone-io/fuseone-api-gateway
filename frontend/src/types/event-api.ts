// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export interface EventApi {
  id: string
  name: string
  description: string
  slug: string
  kafka_connection_id: string
  topic_name: string
  rest_produce: boolean
  rest_consume: boolean
  sse_enabled: boolean
  websocket_enabled: boolean
  websocket_publish: boolean
  websocket_allowed_origins: string[]
  webhook_enabled: boolean
  context_path: string
  plugins: Record<string, unknown>
  consumer_group_prefix: string
  auto_offset_reset: string
  schema_validation: boolean
  /** "active" while the Event API is deployed in an environment. */
  status: string
  created_by?: string
  created_at: string
  updated_at: string
  /** Its deployment in each environment it is deployed in. */
  deployments: EventApiDeployment[]
}

/** An Event API's routes in an environment. */
export interface EventApiDeployment {
  id: string
  event_api_id: string
  environment_id: string
  route_ids: string[]
  /** The settings the routes were built from. */
  snapshot: Pick<EventApi,
    "slug" | "context_path" | "plugins" | "rest_produce" | "rest_consume" | "sse_enabled" | "websocket_enabled"
  >
  deployed_at: string
  deployed_by?: string
  /** The promotion the deployment is of, if any. */
  promotion_request_id?: string
  updated_at: string
  /** The Event API's settings changed since the routes were built. */
  outdated: boolean
}

export interface CreateEventApiRequest {
  name: string
  description?: string
  slug: string
  kafka_connection_id: string
  topic_name: string
  rest_produce?: boolean
  rest_consume?: boolean
  sse_enabled?: boolean
  websocket_enabled?: boolean
  websocket_publish?: boolean
  websocket_allowed_origins?: string[]
  webhook_enabled?: boolean
  context_path?: string
  plugins?: Record<string, unknown>
  consumer_group_prefix?: string
  auto_offset_reset?: string
}

export interface EventApiMetricsRow {
  ts: string
  produce_total: number
  produce_errors: number
  produce_latency_avg: number
  consume_total: number
  consume_messages: number
  sse_connections: number
  sse_messages: number
  ws_connections: number
  ws_messages_in: number
  ws_messages_out: number
  webhook_total: number
  webhook_success: number
  webhook_failed: number
}

export interface EventApiMetricsSummary {
  produce_total: number
  produce_errors: number
  produce_latency_avg: number
  consume_total: number
  consume_messages: number
  sse_connections: number
  sse_messages: number
  ws_connections: number
  ws_messages_in: number
  ws_messages_out: number
  webhook_total: number
  webhook_success: number
  webhook_failed: number
}

export interface ConsumerGroupInfo {
  group_id: string
  state: string
  members: number
  total_lag: number
  partitions?: PartitionLagInfo[]
}

export interface PartitionLagInfo {
  partition: number
  current_offset: number
  log_end_offset: number
  lag: number
  member_id?: string
}

export interface UpdateEventApiRequest {
  name?: string
  description?: string
  slug?: string
  kafka_connection_id?: string
  topic_name?: string
  rest_produce?: boolean
  rest_consume?: boolean
  sse_enabled?: boolean
  websocket_enabled?: boolean
  websocket_publish?: boolean
  websocket_allowed_origins?: string[]
  webhook_enabled?: boolean
  context_path?: string
  plugins?: Record<string, unknown>
  consumer_group_prefix?: string
  auto_offset_reset?: string
  schema_validation?: boolean
}

export interface EventSchema {
  id: string
  event_api_id: string
  version: number
  schema_type: string
  schema_content: Record<string, unknown>
  description: string
  is_active: boolean
  created_at: string
}

export interface EventApiPermission {
  id: string
  event_api_id: string
  consumer_name: string
  can_produce: boolean
  can_consume: boolean
  can_stream: boolean
  created_at: string
  updated_at: string
}

export interface UpsertPermissionRequest {
  consumer_name: string
  can_produce?: boolean
  can_consume?: boolean
  can_stream?: boolean
}
