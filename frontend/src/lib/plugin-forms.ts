// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Plugin form definitions for typed configuration forms
// Each plugin gets a declarative form definition that the PluginFormRenderer
// uses to render proper typed fields instead of a raw JSON textarea.

// --- Type Definitions ---

export interface PluginFieldDef {
  key: string                    // JSON path in config (supports dot notation: "abort.http_status")
  label: string
  description?: string
  type: "string" | "number" | "integer" | "boolean" | "enum" | "password" | "string-array" | "integer-array" | "text" | "json"
  required?: boolean
  defaultValue?: unknown
  placeholder?: string
  placeholderFrom?: (config: FormConfig) => string
  // For enum type
  options?: { value: string; label: string }[]
  // For number/integer type
  min?: number
  max?: number
  step?: number
  suffix?: string               // e.g., "req/s", "ms", "seconds"
  // Conditional rendering
  visibleWhen?: { field: string; value?: unknown; notValue?: unknown }
}

/** Adds a typed item to a list field: trimmed text, or a whole number for
 * integer lists. Empty, invalid and repeated items leave the list as is. */
export function addArrayItem(items: unknown[], input: string, integer: boolean): unknown[] {
  const trimmed = input.trim()
  if (!trimmed) return items
  const item = integer ? Number(trimmed) : trimmed
  if (integer && !Number.isInteger(item)) return items
  if (items.includes(item)) return items
  return [...items, item]
}

/** What a JSON field's text saves: nothing when empty, the parsed value,
 * or why it does not parse. */
export function parseJsonField(text: string): { value: unknown } | { error: string } {
  if (!text.trim()) return { value: undefined }
  try {
    return { value: JSON.parse(text) }
  } catch (e) {
    return { error: e instanceof Error ? e.message : String(e) }
  }
}

/** The text a JSON field shows for a stored value; a value older forms
 * saved as text is shown as it is. */
export function jsonFieldText(value: unknown): string {
  if (value === undefined || value === null) return ""
  if (typeof value === "string") return value
  return JSON.stringify(value, null, 2)
}

export interface PluginFieldGroup {
  title: string
  description?: string
  collapsible?: boolean
  defaultOpen?: boolean
  fields: PluginFieldDef[]
  visibleWhen?: { field: string; value?: unknown; notValue?: unknown }
}

type FormConfig = Record<string, unknown>

export interface PluginFormDef {
  // Display defaults without writing them to the saved configuration.
  displayConfig?: (config: FormConfig) => FormConfig
  // The renderer passes a fresh configuration with one field edited.
  afterEdit?: (next: FormConfig, key: string) => FormConfig
  pluginName: string
  groups: PluginFieldGroup[]
}

// --- Shared Field Groups ---

const REDIS_FIELDS: PluginFieldGroup = {
  title: "Redis Configuration",
  collapsible: true,
  defaultOpen: false,
  visibleWhen: { field: "policy", value: "redis" },
  fields: [
    { key: "redis_host", label: "Host", type: "string", defaultValue: "127.0.0.1", placeholder: "127.0.0.1" },
    { key: "redis_port", label: "Port", type: "integer", defaultValue: 6379, min: 1, max: 65535 },
    { key: "redis_username", label: "Username", type: "string", description: "Redis 6 ACL user; leave empty for the default user" },
    { key: "redis_password", label: "Password", type: "password" },
    { key: "redis_database", label: "Database", type: "integer", defaultValue: 0, min: 0 },
    { key: "redis_timeout", label: "Timeout", type: "integer", defaultValue: 1000, suffix: "ms", min: 1 },
    { key: "redis_ssl", label: "TLS", type: "boolean", defaultValue: false },
    { key: "redis_ssl_verify", label: "Verify Certificate", type: "boolean", defaultValue: false, visibleWhen: { field: "redis_ssl", value: true } },
  ],
}

const REDIS_CLUSTER_FIELDS: PluginFieldGroup = {
  title: "Redis Cluster Configuration",
  collapsible: true,
  defaultOpen: false,
  visibleWhen: { field: "policy", value: "redis-cluster" },
  fields: [
    { key: "redis_cluster_nodes", label: "Cluster Nodes", type: "string-array", placeholder: "host:port" },
    { key: "redis_cluster_name", label: "Cluster Name", type: "string" },
    { key: "redis_password", label: "Cluster Password", type: "password" },
  ],
}

const REDIS_SENTINEL_FIELDS: PluginFieldGroup = {
  title: "Redis Sentinel Configuration",
  description: "Set the sentinels in the JSON tab: redis_sentinels, a list of {\"host\", \"port\"}.",
  collapsible: true,
  defaultOpen: false,
  visibleWhen: { field: "policy", value: "redis-sentinel" },
  fields: [
    { key: "redis_master_name", label: "Master Name", type: "string", placeholder: "mymaster" },
    { key: "redis_role", label: "Role", type: "enum", defaultValue: "master", options: [
      { value: "master", label: "Master" },
      { value: "slave", label: "Replica" },
    ]},
    { key: "redis_password", label: "Redis Password", type: "password" },
    { key: "redis_database", label: "Database", type: "integer", defaultValue: 0, min: 0 },
    { key: "sentinel_username", label: "Sentinel Username", type: "string" },
    { key: "sentinel_password", label: "Sentinel Password", type: "password" },
  ],
}

const REJECTED_FIELDS: PluginFieldDef[] = [
  { key: "rejected_code", label: "Rejected Status Code", type: "integer", defaultValue: 503, min: 200, max: 599 },
  { key: "rejected_msg", label: "Rejected Message", type: "string", placeholder: "Optional rejection body" },
]

// --- Plugin Form Definitions ---

// Authentication

const KEY_AUTH: PluginFormDef = {
  pluginName: "key-auth",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "key", label: "API Key", type: "password", description: "The API key value. Leave empty to auto-generate." },
        { key: "header", label: "Header Name", type: "string", defaultValue: "apikey", placeholder: "apikey", description: "Header name to read the key from" },
        { key: "query", label: "Query Param", type: "string", placeholder: "apikey", description: "Query parameter name to read the key from" },
        { key: "hide_credentials", label: "Hide Credentials", type: "boolean", defaultValue: false, description: "Remove the auth header/param before proxying" },
      ],
    },
  ],
}

const BASIC_AUTH: PluginFormDef = {
  pluginName: "basic-auth",
  groups: [
    {
      title: "Credentials",
      fields: [
        { key: "username", label: "Username", type: "string", required: true },
        { key: "password", label: "Password", type: "password", required: true },
      ],
    },
    {
      title: "Options",
      fields: [
        { key: "hide_credentials", label: "Hide Credentials", type: "boolean", defaultValue: false, description: "Remove the Authorization header before proxying" },
      ],
    },
  ],
}

const JWT_AUTH: PluginFormDef = {
  pluginName: "jwt-auth",
  groups: [
    {
      title: "Token Settings",
      fields: [
        { key: "key", label: "Consumer Key", type: "string", required: true, description: "Unique key to identify the consumer" },
        { key: "secret", label: "Secret", type: "password", description: "Signing secret (for HS256/HS512)" },
        { key: "public_key", label: "Public Key", type: "password", description: "Public key PEM (for RS256/ES256). Supports secret reference.", visibleWhen: { field: "algorithm", notValue: "HS256" } },
        { key: "private_key", label: "Private Key", type: "password", description: "Private key PEM (for RS256/ES256). Supports secret reference.", visibleWhen: { field: "algorithm", notValue: "HS256" } },
        { key: "algorithm", label: "Algorithm", type: "enum", defaultValue: "HS256", options: [
          { value: "HS256", label: "HS256" },
          { value: "HS512", label: "HS512" },
          { value: "RS256", label: "RS256" },
          { value: "ES256", label: "ES256" },
        ]},
      ],
    },
    {
      title: "Validation",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "exp", label: "Expiration", type: "integer", defaultValue: 86400, suffix: "s", description: "Token expiration time" },
        { key: "base64_secret", label: "Base64 Secret", type: "boolean", defaultValue: false, description: "Secret is base64 encoded" },
        { key: "lifetime_grace_period", label: "Grace Period", type: "integer", defaultValue: 0, suffix: "s", description: "Extra time allowed after token expiry" },
        { key: "claims_to_verify", label: "Claims to Verify", type: "string-array", placeholder: "exp", description: "JWT claims to verify" },
      ],
    },
  ],
}

const HMAC_AUTH: PluginFormDef = {
  pluginName: "hmac-auth",
  groups: [
    {
      title: "Credentials",
      fields: [
        { key: "access_key", label: "Access Key", type: "string", required: true },
        { key: "secret_key", label: "Secret Key", type: "password", required: true },
        { key: "algorithm", label: "Algorithm", type: "enum", defaultValue: "hmac-sha256", options: [
          { value: "hmac-sha256", label: "HMAC-SHA256" },
          { value: "hmac-sha512", label: "HMAC-SHA512" },
        ]},
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "clock_skew", label: "Clock Skew", type: "integer", defaultValue: 0, suffix: "s", description: "Allowed time difference" },
        { key: "signed_headers", label: "Signed Headers", type: "string-array", placeholder: "x-date", description: "Required signed headers" },
        { key: "keep_headers", label: "Keep Headers", type: "boolean", defaultValue: false, description: "Keep auth headers after verification" },
        { key: "encode_uri_params", label: "Encode URI Params", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

const OPENID_CONNECT: PluginFormDef = {
  pluginName: "openid-connect",
  groups: [
    {
      title: "Provider",
      fields: [
        { key: "client_id", label: "Client ID", type: "string", required: true },
        { key: "client_secret", label: "Client Secret", type: "password", required: true },
        { key: "discovery", label: "Discovery URL", type: "string", required: true, placeholder: "https://idp.example.com/.well-known/openid-configuration", description: "OpenID Connect discovery endpoint" },
        { key: "realm", label: "Realm", type: "string", defaultValue: "apisix", description: "Realm for WWW-Authenticate header" },
      ],
    },
    {
      title: "Authentication Mode",
      fields: [
        { key: "bearer_only", label: "Bearer Only", type: "boolean", defaultValue: false, description: "Only accept bearer tokens (no redirect flow)" },
        { key: "scope", label: "Scope", type: "string", defaultValue: "openid", placeholder: "openid profile email" },
        { key: "token_endpoint_auth_method", label: "Auth Method", type: "enum", defaultValue: "client_secret_basic", options: [
          { value: "client_secret_basic", label: "Client Secret Basic" },
          { value: "client_secret_post", label: "Client Secret Post" },
          { value: "private_key_jwt", label: "Private Key JWT" },
        ]},
      ],
    },
    {
      title: "Redirect & Session",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "redirect_uri", label: "Redirect URI", type: "string", placeholder: "/callback", description: "OAuth2 redirect URI" },
        { key: "logout_path", label: "Logout Path", type: "string", defaultValue: "/logout" },
        { key: "post_logout_redirect_uri", label: "Post-Logout Redirect", type: "string", placeholder: "/" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s" },
        { key: "set_access_token_header", label: "Set Access Token Header", type: "boolean", defaultValue: true },
        { key: "set_id_token_header", label: "Set ID Token Header", type: "boolean", defaultValue: true },
        { key: "set_userinfo_header", label: "Set Userinfo Header", type: "boolean", defaultValue: true },
      ],
    },
    {
      title: "Introspection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "introspection_endpoint", label: "Introspection Endpoint", type: "string", placeholder: "https://idp.example.com/introspect" },
        { key: "introspection_endpoint_auth_method", label: "Auth Method", type: "enum", defaultValue: "client_secret_basic", options: [
          { value: "client_secret_basic", label: "Client Secret Basic" },
          { value: "client_secret_post", label: "Client Secret Post" },
        ]},
      ],
    },
  ],
}

const FORWARD_AUTH: PluginFormDef = {
  pluginName: "forward-auth",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "uri", label: "Auth Service URI", type: "string", required: true, placeholder: "http://auth-service:8080/verify", description: "URI of the external auth service" },
        { key: "request_method", label: "Request Method", type: "enum", defaultValue: "GET", options: [
          { value: "GET", label: "GET" },
          { value: "POST", label: "POST" },
        ]},
        { key: "request_headers", label: "Request Headers", type: "string-array", placeholder: "Authorization", description: "Headers to forward to auth service" },
        { key: "upstream_headers", label: "Upstream Headers", type: "string-array", placeholder: "X-User-Id", description: "Headers from auth response to set in upstream request" },
        { key: "client_headers", label: "Client Headers", type: "string-array", placeholder: "Location", description: "Headers from auth response to set in client response (on failure)" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3000, suffix: "ms", min: 1 },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, suffix: "ms" },
        { key: "keepalive_pool", label: "Keepalive Pool Size", type: "integer", defaultValue: 5 },
        { key: "status_on_error", label: "Status on Error", type: "integer", defaultValue: 403, min: 200, max: 599, description: "Status code to return when auth service is unavailable" },
      ],
    },
  ],
}

// Security

const IP_RESTRICTION: PluginFormDef = {
  pluginName: "ip-restriction",
  groups: [
    {
      title: "Access Control",
      fields: [
        { key: "_mode", label: "Mode", type: "enum", defaultValue: "whitelist", options: [
          { value: "whitelist", label: "Whitelist (allow only)" },
          { value: "blacklist", label: "Blacklist (deny only)" },
        ], description: "Choose whether to allow or deny the listed IPs" },
        { key: "whitelist", label: "Allowed IPs", type: "string-array", placeholder: "192.168.1.0/24", description: "IP addresses or CIDR ranges to allow", visibleWhen: { field: "_mode", value: "whitelist" } },
        { key: "blacklist", label: "Blocked IPs", type: "string-array", placeholder: "10.0.0.0/8", description: "IP addresses or CIDR ranges to deny", visibleWhen: { field: "_mode", value: "blacklist" } },
        { key: "message", label: "Rejection Message", type: "string", placeholder: "Your IP address is not allowed", description: "Custom message shown when access is denied" },
      ],
    },
  ],
}

const URI_BLOCKER: PluginFormDef = {
  pluginName: "uri-blocker",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "block_rules", label: "Block Rules", type: "string-array", required: true, placeholder: "/admin.*", description: "Regex patterns of URIs to block" },
        ...REJECTED_FIELDS,
        { key: "case_insensitive", label: "Case Insensitive", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const CORS: PluginFormDef = {
  pluginName: "cors",
  groups: [
    {
      title: "Origins & Methods",
      fields: [
        { key: "allow_origins", label: "Allow Origins", type: "string", defaultValue: "*", placeholder: "https://example.com", description: "Comma-separated origins, or * for all" },
        { key: "allow_methods", label: "Allow Methods", type: "string", defaultValue: "*", placeholder: "GET,POST,PUT,DELETE", description: "Comma-separated HTTP methods" },
        { key: "allow_credential", label: "Allow Credentials", type: "boolean", defaultValue: false, description: "Set Access-Control-Allow-Credentials header" },
      ],
    },
    {
      title: "Headers & Cache",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "allow_headers", label: "Allow Headers", type: "string", defaultValue: "*", placeholder: "Content-Type,Authorization", description: "Comma-separated allowed request headers" },
        { key: "expose_headers", label: "Expose Headers", type: "string", placeholder: "X-Total-Count", description: "Headers exposed to the browser" },
        { key: "max_age", label: "Max Age", type: "integer", defaultValue: 5, suffix: "s", description: "How long preflight results can be cached" },
      ],
    },
  ],
}

const CSRF: PluginFormDef = {
  pluginName: "csrf",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "name", label: "Cookie Name", type: "string", defaultValue: "apisix-csrf-token", description: "Name of the CSRF token cookie" },
        { key: "expires", label: "Token Expiry", type: "integer", defaultValue: 7200, suffix: "s" },
        { key: "key", label: "Signing Key", type: "password", required: true, description: "Key used to sign the CSRF token" },
      ],
    },
  ],
}

const CONSUMER_RESTRICTION: PluginFormDef = {
  pluginName: "consumer-restriction",
  groups: [
    {
      title: "Restriction",
      fields: [
        { key: "type", label: "Restriction Type", type: "enum", defaultValue: "consumer_name", options: [
          { value: "consumer_name", label: "Consumer Name" },
          { value: "consumer_group_id", label: "Consumer Group" },
          { value: "service_id", label: "Service ID" },
        ]},
        { key: "_mode", label: "Mode", type: "enum", defaultValue: "whitelist", options: [
          { value: "whitelist", label: "Whitelist (allow only)" },
          { value: "blacklist", label: "Blacklist (deny only)" },
        ]},
        { key: "whitelist", label: "Allowed", type: "string-array", placeholder: "consumer-name", visibleWhen: { field: "_mode", value: "whitelist" } },
        { key: "blacklist", label: "Blocked", type: "string-array", placeholder: "consumer-name", visibleWhen: { field: "_mode", value: "blacklist" } },
        ...REJECTED_FIELDS,
      ],
    },
  ],
}

// Traffic Control

const LIMIT_REQ: PluginFormDef = {
  pluginName: "limit-req",
  groups: [
    {
      title: "Rate Limiting",
      fields: [
        { key: "rate", label: "Rate", type: "number", required: true, min: 0, step: 0.1, suffix: "req/s", description: "Requests per second threshold" },
        { key: "burst", label: "Burst", type: "number", required: true, min: 0, description: "Excess requests allowed to be delayed" },
        { key: "key_type", label: "Key Type", type: "enum", defaultValue: "var", options: [
          { value: "var", label: "Single Variable" },
          { value: "var_combination", label: "Variable Combination" },
        ]},
        { key: "key", label: "Key", type: "string", required: true, defaultValue: "remote_addr", description: "Whose requests count together: remote_addr per client IP address (clients behind one address share the limit), consumer_name per authenticated consumer, or a combination such as $consumer_name $http_x_tenant." },
        ...REJECTED_FIELDS,
      ],
    },
    {
      title: "Storage Policy",
      description: "The API Gateway keeps these counters in each gateway instance: the local policy alone.",
      fields: [
        { key: "policy", label: "Policy", type: "enum", defaultValue: "local", options: [
          { value: "local", label: "Local (in-memory)" },
        ]},
      ],
    },
  ],
}

const LIMIT_CONN: PluginFormDef = {
  pluginName: "limit-conn",
  groups: [
    {
      title: "Concurrency Limiting",
      fields: [
        { key: "conn", label: "Max Connections", type: "integer", required: true, min: 1, description: "Maximum concurrent connections" },
        { key: "burst", label: "Burst", type: "integer", required: true, min: 0, description: "Extra connections allowed to queue" },
        { key: "default_conn_delay", label: "Connection Delay", type: "number", required: true, min: 0, step: 0.001, suffix: "s", description: "Delay for burst connections" },
        { key: "key_type", label: "Key Type", type: "enum", defaultValue: "var", options: [
          { value: "var", label: "Single Variable" },
          { value: "var_combination", label: "Variable Combination" },
        ]},
        { key: "key", label: "Key", type: "string", required: true, defaultValue: "remote_addr", description: "Whose requests count together: remote_addr per client IP address (clients behind one address share the limit), consumer_name per authenticated consumer, or a combination such as $consumer_name $http_x_tenant." },
        { key: "rejected_code", label: "Rejected Status Code", type: "integer", defaultValue: 503, min: 200, max: 599 },
        { key: "only_use_default_delay", label: "Only Use Default Delay", type: "boolean", defaultValue: false },
      ],
    },
    {
      title: "Storage Policy",
      description: "The API Gateway keeps these counters in each gateway instance: the local policy alone.",
      fields: [
        { key: "policy", label: "Policy", type: "enum", defaultValue: "local", options: [
          { value: "local", label: "Local (in-memory)" },
        ]},
      ],
    },
  ],
}

const LIMIT_COUNT: PluginFormDef = {
  pluginName: "limit-count",
  groups: [
    {
      title: "Request Quota",
      fields: [
        { key: "count", label: "Request Count", type: "integer", required: true, min: 1, description: "Max number of requests in the time window. A variable such as $http_x_quota works in the JSON tab." },
        { key: "time_window", label: "Time Window", type: "integer", required: true, min: 1, suffix: "s", description: "Duration of the counting window" },
        { key: "window_type", label: "Window", type: "enum", defaultValue: "fixed", options: [
          { value: "fixed", label: "Fixed" },
          { value: "sliding", label: "Sliding" },
        ], description: "A sliding window also weighs the previous window, smoothing bursts at the boundary" },
        { key: "key_type", label: "Key Type", type: "enum", defaultValue: "var", options: [
          { value: "var", label: "Single Variable" },
          { value: "var_combination", label: "Variable Combination" },
          { value: "constant", label: "Constant" },
        ]},
        { key: "key", label: "Key", type: "string", required: true, defaultValue: "remote_addr", description: "Whose requests count together: remote_addr per client IP address (clients behind one address share the limit), consumer_name per authenticated consumer, a combination such as $consumer_name $http_x_tenant, or a constant. Without a value, the client address is used. Several limits per request: rules, in the JSON tab." },
        { key: "group", label: "Group", type: "string", placeholder: "shared-group", description: "Share counter across routes with the same group" },
        ...REJECTED_FIELDS,
        { key: "show_limit_quota_header", label: "Show Limit Headers", type: "boolean", defaultValue: true, description: "Include X-RateLimit-* headers in response" },
        { key: "allow_degradation", label: "Allow on Failure", type: "boolean", defaultValue: false, description: "Let requests through when the counter store cannot be reached" },
      ],
    },
    {
      title: "Storage Policy",
      fields: [
        { key: "policy", label: "Policy", type: "enum", defaultValue: "local", options: [
          { value: "local", label: "Local (in-memory)" },
          { value: "redis", label: "Redis" },
          { value: "redis-cluster", label: "Redis Cluster" },
          { value: "redis-sentinel", label: "Redis Sentinel" },
        ]},
      ],
    },
    REDIS_FIELDS,
    REDIS_CLUSTER_FIELDS,
    REDIS_SENTINEL_FIELDS,
  ],
}

const TRAFFIC_SPLIT: PluginFormDef = {
  pluginName: "traffic-split",
  groups: [
    {
      title: "Traffic Split",
      description: "Route traffic to different upstreams based on weights or conditions. Use the JSON tab for advanced match rules.",
      fields: [
        { key: "rules", label: "Rules (JSON)", type: "json", required: true, placeholder: `[{
  "weighted_upstreams": [
    { "upstream": { "type": "roundrobin", "nodes": {"host:80": 1} }, "weight": 2 },
    { "weight": 1 }
  ]
}]`, description: "Array of rules with weighted_upstreams. Last entry with only weight uses the route's original upstream." },
      ],
    },
  ],
}

const REQUEST_ID: PluginFormDef = {
  pluginName: "request-id",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "header_name", label: "Header Name", type: "string", defaultValue: "X-Request-Id", placeholder: "X-Request-Id" },
        { key: "include_in_response", label: "Include in Response", type: "boolean", defaultValue: true, description: "Add the request ID header to the response" },
        { key: "algorithm", label: "Algorithm", type: "enum", defaultValue: "uuid", options: [
          { value: "uuid", label: "UUID" },
          { value: "nanoid", label: "Nano ID" },
          { value: "range_id", label: "Range ID" },
        ]},
      ],
    },
  ],
}

const PROXY_CACHE: PluginFormDef = {
  pluginName: "proxy-cache",
  groups: [
    {
      title: "Where Answers Are Kept",
      description: "Disk keeps answers in files that survive restarts and lets the upstream's Cache-Control, Expires or X-Accel-Expires decide how long; memory keeps them in the gateway's memory for Cache TTL and follows the client's Cache-Control when asked. The zone must be of the same kind (default zones: disk_cache_one on disk, memory_cache in memory).",
      fields: [
        { key: "cache_strategy", label: "Cache Strategy", type: "enum", defaultValue: "disk", options: [
          { value: "disk", label: "Disk" },
          { value: "memory", label: "Memory" },
        ]},
        { key: "cache_zone", label: "Cache Zone", type: "string", defaultValue: "disk_cache_one", description: "A zone of the gateway's cache configuration, of the chosen kind" },
        { key: "cache_ttl", label: "Cache TTL", type: "integer", defaultValue: 300, min: 1, suffix: "s", description: "Memory only: how long an answer is kept (disk follows the upstream's headers)" },
        { key: "max_resp_body_size", label: "Largest Body", type: "integer", defaultValue: 67108864, min: 1, suffix: "bytes", description: "Larger answers pass through without being kept" },
      ],
    },
    {
      title: "What Is Cached",
      fields: [
        { key: "cache_key", label: "Cache Key", type: "string-array", defaultValue: ["$host", "$request_uri"], description: "Parts joined into the key: $variables or text (two characters or more)" },
        { key: "cache_method", label: "Cache Methods", type: "string-array", defaultValue: ["GET", "HEAD"], placeholder: "GET", description: "GET, HEAD or POST" },
        { key: "cache_http_status", label: "Cache Status Codes", type: "integer-array", defaultValue: [200, 301, 404], placeholder: "200", description: "Answers with other statuses are not kept" },
        { key: "consumer_isolation", label: "Per-Consumer Entries", type: "boolean", defaultValue: true, description: "Each authenticated consumer gets its own entries, unless the key already names the consumer" },
        { key: "cache_set_cookie", label: "Keep Answers That Set Cookies", type: "boolean", defaultValue: false, description: "Off: answers with Set-Cookie are never kept (memory only; disk never keeps them)" },
      ],
    },
    {
      title: "Skipping the Cache",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "cache_bypass", label: "Bypass When", type: "string-array", placeholder: "$arg_nocache", description: "Values joined: when not empty and not 0, the answer comes from the upstream" },
        { key: "no_cache", label: "Do Not Store When", type: "string-array", placeholder: "$arg_nostore", description: "Values joined: when not empty and not 0, the answer is not kept" },
        { key: "cache_control", label: "Follow Client Cache-Control", type: "boolean", defaultValue: false, description: "Memory only: no-cache, no-store, max-age, max-stale, min-fresh and only-if-cached from the client; the upstream's max-age sets how long" },
        { key: "hide_cache_headers", label: "Hide Cache Headers", type: "boolean", defaultValue: false, description: "Remove Cache-Control and Expires from the answers sent" },
      ],
    },
  ],
}

const GRAPHQL_PROXY_CACHE: PluginFormDef = {
  pluginName: "graphql-proxy-cache",
  groups: [
    {
      title: "Where Answers Are Kept",
      description: "Answers to GraphQL queries are kept by the route, the consumer (or client address) and the whole request body, so the same query with other variables is another entry. A mutation is never cached: it always reaches the upstream. Remove an entry through the purge route of Public API.",
      fields: [
        { key: "cache_strategy", label: "Cache Strategy", type: "enum", defaultValue: "disk", options: [
          { value: "disk", label: "Disk" },
          { value: "memory", label: "Memory" },
        ]},
        { key: "cache_zone", label: "Cache Zone", type: "string", defaultValue: "disk_cache_one", description: "A zone of the gateway's cache configuration, of the chosen kind (memory_cache for memory)" },
        { key: "cache_ttl", label: "Cache TTL", type: "integer", defaultValue: 300, min: 1, suffix: "s", description: "How long an answer is kept (on disk the upstream's Cache-Control or Expires decides first)" },
      ],
    },
    {
      title: "Who Shares Entries",
      fields: [
        { key: "consumer_isolation", label: "Per-Consumer Entries", type: "boolean", defaultValue: true, description: "Each consumer, or each client address without one, gets its own entries; off, everyone shares them" },
        { key: "cache_set_cookie", label: "Keep Answers That Set Cookies", type: "boolean", defaultValue: false, description: "Off: answers with Set-Cookie are never kept" },
      ],
    },
  ],
}

const PUBLIC_API: PluginFormDef = {
  pluginName: "public-api",
  groups: [
    {
      title: "Plugin API",
      description: "Serves a plugin's own API on this route. The gateway exposes the GraphQL cache purge: PURGE /apisix/plugin/graphql-proxy-cache/{strategy}/{route_id}/{key}. Protect the route with an authentication plugin.",
      fields: [
        { key: "uri", label: "API Path", type: "string", description: "Usually empty: the API is served at the request's path, so give the route the path /apisix/plugin/graphql-proxy-cache/*. A fixed path here serves that one path whatever the request's" },
      ],
    },
  ],
}

// Transformation

const PROXY_REWRITE: PluginFormDef = {
  pluginName: "proxy-rewrite",
  groups: [
    {
      title: "URI Rewrite",
      fields: [
        { key: "uri", label: "New URI", type: "string", placeholder: "/new/path", description: "Static URI replacement" },
        { key: "host", label: "New Host", type: "string", placeholder: "api.example.com", description: "Rewrite the Host header" },
        { key: "method", label: "Override Method", type: "enum", options: [
          { value: "", label: "No override" },
          { value: "GET", label: "GET" },
          { value: "POST", label: "POST" },
          { value: "PUT", label: "PUT" },
          { value: "DELETE", label: "DELETE" },
          { value: "PATCH", label: "PATCH" },
        ]},
      ],
    },
    {
      title: "Regex URI Rewrite",
      collapsible: true,
      defaultOpen: false,
      description: "Use regex patterns for dynamic URI rewriting",
      fields: [
        { key: "regex_uri.0", label: "Match Pattern", type: "string", placeholder: "^/api/(.*)", description: "Regex pattern to match" },
        { key: "regex_uri.1", label: "Replacement", type: "string", placeholder: "/$1", description: "Replacement template" },
      ],
    },
    {
      title: "Headers",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "headers.set", label: "Set Headers (JSON)", type: "json", placeholder: '{"X-Custom": "value"}', description: "Headers to set (overwrite existing)" },
        { key: "headers.add", label: "Add Headers (JSON)", type: "json", placeholder: '{"X-Extra": "value"}', description: "Headers to add (append)" },
        { key: "headers.remove", label: "Remove Headers", type: "string-array", placeholder: "X-Unwanted", description: "Headers to remove" },
      ],
    },
  ],
}

const RESPONSE_REWRITE: PluginFormDef = {
  pluginName: "response-rewrite",
  groups: [
    {
      title: "Response Override",
      fields: [
        { key: "status_code", label: "Status Code", type: "integer", min: 200, max: 599, placeholder: "200", description: "Override the response status code" },
        { key: "body", label: "Response Body", type: "text", placeholder: '{"message": "ok"}', description: "Override the response body" },
        { key: "body_base64", label: "Body is Base64", type: "boolean", defaultValue: false, description: "Body value is base64 encoded" },
      ],
    },
    {
      title: "Headers",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "headers.set", label: "Set Headers (JSON)", type: "json", placeholder: '{"X-Custom": "value"}', description: "Headers to set (overwrite existing)" },
        { key: "headers.add", label: "Add Headers (JSON)", type: "json", placeholder: '{"X-Extra": "value"}', description: "Headers to add (append)" },
        { key: "headers.remove", label: "Remove Headers", type: "string-array", placeholder: "X-Unwanted", description: "Headers to remove" },
      ],
    },
  ],
}

const GRPC_TRANSCODE: PluginFormDef = {
  pluginName: "grpc-transcode",
  groups: [
    {
      title: "gRPC Mapping",
      description: "The route calls one unary method: the request's JSON body, form or query becomes its input message",
      fields: [
        { key: "proto_id", label: "Proto ID", type: "string", required: true, description: "ID of a proto under Configuration > gRPC Protos" },
        { key: "service", label: "Service Name", type: "string", required: true, placeholder: "package.ServiceName", description: "Fully qualified gRPC service name, package included" },
        { key: "method", label: "Method", type: "string", required: true, placeholder: "MethodName", description: "Unary gRPC method to invoke" },
        { key: "deadline", label: "Deadline", type: "number", defaultValue: 0, min: 0, suffix: "ms", description: "Sent to the service as grpc-timeout (0 = none)" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        {
          key: "pb_option",
          label: "Protobuf Options",
          type: "string-array",
          placeholder: "enum_as_value",
          description:
            "enum_as_name | enum_as_value; int64_as_number | int64_as_string | int64_as_hexstring; auto_default_values | no_default_values | use_default_values | use_default_metatable",
        },
        { key: "show_status_in_body", label: "Show Status in Body", type: "boolean", defaultValue: false, description: "Put the decoded grpc-status-details-bin in the error body" },
        {
          key: "status_detail_type",
          label: "Status Detail Type",
          type: "string",
          placeholder: "google.rpc.ErrorInfo",
          description: "Message type the error details are decoded as (must be in the proto)",
          visibleWhen: { field: "show_status_in_body", value: true },
        },
        { key: "max_resp_body_size", label: "Max Response Size", type: "integer", defaultValue: 67108864, min: 1, suffix: "bytes", description: "Largest answer transcoded" },
      ],
    },
  ],
}

const FAULT_INJECTION: PluginFormDef = {
  pluginName: "fault-injection",
  groups: [
    {
      title: "Abort (Error Injection)",
      collapsible: true,
      defaultOpen: true,
      fields: [
        { key: "abort.http_status", label: "HTTP Status", type: "integer", min: 200, max: 599, placeholder: "503", description: "Status code to return" },
        { key: "abort.body", label: "Response Body", type: "string", placeholder: "Service unavailable", description: "Body to return" },
        { key: "abort.percentage", label: "Percentage", type: "number", min: 0, max: 100, step: 0.1, suffix: "%", description: "Percentage of requests to abort" },
      ],
    },
    {
      title: "Delay (Latency Injection)",
      collapsible: true,
      defaultOpen: true,
      fields: [
        { key: "delay.duration", label: "Duration", type: "number", min: 0, step: 0.001, suffix: "s", description: "Delay duration" },
        { key: "delay.percentage", label: "Percentage", type: "number", min: 0, max: 100, step: 0.1, suffix: "%", description: "Percentage of requests to delay" },
      ],
    },
  ],
}

const REDIRECT: PluginFormDef = {
  pluginName: "redirect",
  groups: [
    {
      title: "Redirect",
      fields: [
        { key: "http_to_https", label: "HTTP → HTTPS", type: "boolean", defaultValue: false, description: "Redirect all HTTP requests to HTTPS" },
        { key: "uri", label: "Target URI", type: "string", placeholder: "/new-path", description: "Static redirect target (supports NGINX variables)" },
        { key: "ret_code", label: "Status Code", type: "enum", defaultValue: "302", options: [
          { value: "301", label: "301 Moved Permanently" },
          { value: "302", label: "302 Found" },
          { value: "303", label: "303 See Other" },
          { value: "307", label: "307 Temporary Redirect" },
          { value: "308", label: "308 Permanent Redirect" },
        ]},
        { key: "encode_uri", label: "Encode URI", type: "boolean", defaultValue: false, description: "Encode the URI before redirecting" },
      ],
    },
    {
      title: "Regex Redirect",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "regex_uri.0", label: "Match Pattern", type: "string", placeholder: "^/old/(.*)" },
        { key: "regex_uri.1", label: "Replacement", type: "string", placeholder: "/new/$1" },
      ],
    },
  ],
}

// Observability

const PROMETHEUS: PluginFormDef = {
  pluginName: "prometheus",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "prefer_name", label: "Prefer Route Name", type: "boolean", defaultValue: false, description: "Use route name instead of URI in metrics labels" },
      ],
    },
  ],
}

const HTTP_LOGGER: PluginFormDef = {
  pluginName: "http-logger",
  groups: [
    {
      title: "Endpoint",
      fields: [
        { key: "uri", label: "Logger URI", type: "string", required: true, placeholder: "http://log-server:8080/logs", description: "HTTP endpoint to send logs" },
        { key: "auth_header", label: "Auth Header", type: "password", placeholder: "Bearer token...", description: "Authorization header for the log endpoint" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true, description: "Verify SSL certificate of the log endpoint" },
      ],
    },
    {
      title: "Batching & Retry",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s" },
        { key: "batch_max_size", label: "Batch Max Size", type: "integer", defaultValue: 1000, min: 1, description: "Max entries per batch" },
        { key: "inactive_timeout", label: "Inactive Timeout", type: "integer", defaultValue: 5, suffix: "s", description: "Max time to wait before sending a partial batch" },
        { key: "buffer_duration", label: "Buffer Duration", type: "integer", defaultValue: 60, suffix: "s" },
        { key: "max_retry_count", label: "Max Retries", type: "integer", defaultValue: 0 },
        { key: "retry_delay", label: "Retry Delay", type: "integer", defaultValue: 1, suffix: "s" },
        { key: "concat_method", label: "Concat Method", type: "enum", defaultValue: "json", options: [
          { value: "json", label: "JSON" },
          { value: "new_line", label: "New Line" },
        ]},
      ],
    },
    {
      title: "Body Capture",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false, description: "Log the full request body" },
        { key: "include_req_body_expr", label: "Request Body Condition", type: "text", placeholder: '[["http_x_debug","==","true"]]', description: "Only capture request body when expression matches (lua-resty-expr)" },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false, description: "Log the full response body" },
        { key: "include_resp_body_expr", label: "Response Body Condition", type: "text", placeholder: '[["http_x_debug","==","true"]]', description: "Only capture response body when expression matches (lua-resty-expr)" },
      ],
    },
  ],
}

const KAFKA_LOGGER: PluginFormDef = {
  pluginName: "kafka-logger",
  groups: [
    {
      title: "Kafka Connection",
      fields: [
        { key: "broker_list", label: "Brokers (JSON)", type: "json", required: true, placeholder: '[{"host":"kafka","port":9092}]', description: "Kafka broker addresses as JSON array of {host, port} objects" },
        { key: "kafka_topic", label: "Topic", type: "string", required: true, placeholder: "apisix-logs" },
        { key: "producer_type", label: "Producer Type", type: "enum", defaultValue: "async", options: [
          { value: "async", label: "Async" },
          { value: "sync", label: "Sync" },
        ]},
        { key: "required_acks", label: "Required Acks", type: "enum", defaultValue: "1", options: [
          { value: "0", label: "None (0)" },
          { value: "1", label: "Leader (1)" },
          { value: "-1", label: "All (-1)" },
        ]},
      ],
    },
    {
      title: "SASL Authentication",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "producer_sasl.mechanism", label: "SASL Mechanism", type: "enum", options: [
          { value: "", label: "None (disabled)" },
          { value: "PLAIN", label: "PLAIN" },
          { value: "SCRAM-SHA-256", label: "SCRAM-SHA-256" },
          { value: "SCRAM-SHA-512", label: "SCRAM-SHA-512" },
        ]},
        { key: "producer_sasl.user", label: "Username", type: "string", placeholder: "kafka-user" },
        { key: "producer_sasl.password", label: "Password", type: "password" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "key", label: "Partition Key", type: "string", placeholder: "route_id", description: "Key for Kafka partitioning" },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s" },
        { key: "batch_max_size", label: "Batch Max Size", type: "integer", defaultValue: 1000, min: 1 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
        { key: "max_req_body_bytes", label: "Max Request Body Size", type: "integer", defaultValue: 524288, suffix: "bytes", description: "Max request body size to log (truncated beyond)" },
        { key: "max_resp_body_bytes", label: "Max Response Body Size", type: "integer", defaultValue: 524288, suffix: "bytes", description: "Max response body size to log (truncated beyond)" },
      ],
    },
  ],
}

const SYSLOG: PluginFormDef = {
  pluginName: "syslog",
  groups: [
    {
      title: "Syslog Server",
      fields: [
        { key: "host", label: "Host", type: "string", required: true, placeholder: "127.0.0.1" },
        { key: "port", label: "Port", type: "integer", required: true, defaultValue: 514, min: 1, max: 65535 },
        { key: "tls", label: "Use TLS", type: "boolean", defaultValue: false },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "flush_limit", label: "Flush Limit", type: "integer", defaultValue: 4096, suffix: "bytes" },
        { key: "drop_limit", label: "Drop Limit", type: "integer", defaultValue: 1048576, suffix: "bytes" },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s" },
        { key: "sock_type", label: "Socket Type", type: "enum", defaultValue: "tcp", options: [
          { value: "tcp", label: "TCP" },
          { value: "udp", label: "UDP" },
        ]},
        { key: "batch_max_size", label: "Batch Max Size", type: "integer", defaultValue: 1000 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const ZIPKIN: PluginFormDef = {
  pluginName: "zipkin",
  groups: [
    {
      title: "Zipkin",
      fields: [
        { key: "endpoint", label: "Collector Endpoint", type: "string", required: true, placeholder: "http://zipkin:9411/api/v2/spans", description: "Zipkin collector HTTP endpoint" },
        { key: "sample_ratio", label: "Sample Ratio", type: "number", required: true, defaultValue: 1, min: 0, max: 1, step: 0.01, description: "Sampling rate (0-1, 1 = 100%)" },
        { key: "service_name", label: "Service Name", type: "string", defaultValue: "fuseone-gateway", placeholder: "fuseone-gateway" },
        { key: "server_addr", label: "Server Address", type: "string", placeholder: "192.168.1.100", description: "Gateway node IP for span tags" },
      ],
    },
  ],
}

const OPENTELEMETRY: PluginFormDef = {
  pluginName: "opentelemetry",
  groups: [
    {
      title: "Configuration",
      description: "Most OpenTelemetry settings are configured globally. Per-route overrides:",
      fields: [
        { key: "sampler.name", label: "Sampler", type: "enum", defaultValue: "always_on", options: [
          { value: "always_on", label: "Always On" },
          { value: "always_off", label: "Always Off" },
          { value: "trace_id_ratio", label: "Trace ID Ratio" },
          { value: "parent_based_always_on", label: "Parent Based (Always On)" },
          { value: "parent_based_always_off", label: "Parent Based (Always Off)" },
          { value: "parent_based_trace_id_ratio", label: "Parent Based (Ratio)" },
        ]},
        { key: "sampler.options.fraction", label: "Sample Fraction", type: "number", min: 0, max: 1, step: 0.01, defaultValue: 1, description: "Sampling rate (0-1)", visibleWhen: { field: "sampler.name", value: "trace_id_ratio" } },
        { key: "additional_attributes", label: "Extra Attributes (JSON)", type: "json", placeholder: '["key","value"]', description: "Additional span attributes as JSON arrays" },
      ],
    },
  ],
}

// --- Additional Plugins ---

const API_BREAKER: PluginFormDef = {
  pluginName: "api-breaker",
  groups: [
    {
      title: "Circuit Breaker",
      fields: [
        { key: "break_response_code", label: "Break Response Code", type: "integer", required: true, defaultValue: 502, min: 200, max: 599, description: "Status code returned when circuit is open" },
        { key: "max_breaker_sec", label: "Max Break Duration", type: "integer", defaultValue: 300, suffix: "s", description: "Maximum time the circuit stays open (exponential backoff up to this)" },
        { key: "unhealthy.http_statuses", label: "Unhealthy Status Codes", type: "integer-array", placeholder: "500", description: "Response codes that count as failures" },
        { key: "unhealthy.failures", label: "Failure Threshold", type: "integer", defaultValue: 3, min: 1, description: "Consecutive failures before opening circuit" },
      ],
    },
    {
      title: "Recovery",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "healthy.http_statuses", label: "Healthy Status Codes", type: "integer-array", placeholder: "200", description: "Response codes that count as success (to close circuit)" },
        { key: "healthy.successes", label: "Success Threshold", type: "integer", defaultValue: 3, min: 1, description: "Consecutive successes before closing circuit" },
      ],
    },
  ],
}

const MOCKING: PluginFormDef = {
  pluginName: "mocking",
  groups: [
    {
      title: "Mock Response",
      fields: [
        { key: "response_status", label: "Status Code", type: "integer", defaultValue: 200, min: 100, max: 599, description: "HTTP status code to return" },
        { key: "content_type", label: "Content Type", type: "string", defaultValue: "application/json", placeholder: "application/json" },
        { key: "response_example", label: "Response Body", type: "text", placeholder: '{"message": "mock response"}', description: "Static response body to return" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "delay", label: "Response Delay", type: "integer", defaultValue: 0, suffix: "ms", min: 0, description: "Simulated response delay" },
        { key: "response_schema", label: "JSON Schema", type: "text", placeholder: '{"type":"object","properties":{}}', description: "JSON Schema to auto-generate response (alternative to static body)" },
        { key: "with_mock_header", label: "Add Mock Header", type: "boolean", defaultValue: true, description: "Add X-Mock-By header to response" },
      ],
    },
  ],
}

const PROXY_MIRROR: PluginFormDef = {
  pluginName: "proxy-mirror",
  groups: [
    {
      title: "Mirror Settings",
      fields: [
        { key: "host", label: "Mirror Host", type: "string", required: true, placeholder: "http://debug-collector:9080", description: "Target host to mirror traffic to (include scheme)" },
        { key: "path", label: "Mirror Path", type: "string", placeholder: "/mirror", description: "Override URI path for mirrored requests" },
        { key: "sample_ratio", label: "Sample Ratio", type: "number", defaultValue: 1, min: 0.00001, max: 1, step: 0.01, description: "Percentage of requests to mirror (0-1)" },
      ],
    },
  ],
}

const CLIENT_CONTROL: PluginFormDef = {
  pluginName: "client-control",
  groups: [
    {
      title: "Client Controls",
      fields: [
        { key: "max_body_size", label: "Max Body Size", type: "integer", min: 0, suffix: "bytes", description: "Maximum request body size (0 = unlimited). Requests exceeding this get 413." },
      ],
    },
  ],
}

const REAL_IP: PluginFormDef = {
  pluginName: "real-ip",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "source", label: "Source Header", type: "string", required: true, defaultValue: "http_x_forwarded_for", placeholder: "http_x_forwarded_for", description: "NGINX variable containing the real client IP" },
        { key: "trusted_addresses", label: "Trusted Addresses", type: "string-array", placeholder: "10.0.0.0/8", description: "Trusted proxy IP ranges (CIDR notation)" },
        { key: "recursive", label: "Recursive", type: "boolean", defaultValue: false, description: "Recursively search for the client IP in X-Forwarded-For" },
      ],
    },
  ],
}

const AUTHZ_KEYCLOAK: PluginFormDef = {
  pluginName: "authz-keycloak",
  groups: [
    {
      title: "Keycloak Server",
      description: "Set the token endpoint or a discovery URL (uma2-configuration also gives the resource registration endpoint).",
      fields: [
        { key: "discovery", label: "Discovery URL", type: "string", placeholder: "https://keycloak.example.com/realms/master/.well-known/uma2-configuration" },
        { key: "token_endpoint", label: "Token Endpoint", type: "string", placeholder: "https://keycloak.example.com/realms/master/protocol/openid-connect/token", description: "Used instead of the discovered one" },
        { key: "client_id", label: "Client ID", type: "string", required: true },
        { key: "client_secret", label: "Client Secret", type: "password", description: "Needed for lazy load paths and the password grant" },
      ],
    },
    {
      title: "Policy & Permissions",
      collapsible: true,
      defaultOpen: true,
      fields: [
        { key: "policy_enforcement_mode", label: "Enforcement Mode", type: "enum", defaultValue: "ENFORCING", options: [
          { value: "ENFORCING", label: "Enforcing" },
          { value: "PERMISSIVE", label: "Permissive" },
        ]},
        { key: "permissions", label: "Permissions", type: "string-array", placeholder: "resource#scope1,scope2", description: "Every permission must be granted with all its scopes" },
        { key: "lazy_load_paths", label: "Lazy Load Paths", type: "boolean", defaultValue: false, description: "Ask Keycloak for the resources matching the request path instead of fixed permissions" },
        { key: "resource_registration_endpoint", label: "Resource Registration Endpoint", type: "string", visibleWhen: { field: "lazy_load_paths", value: true } },
        { key: "http_method_as_scope", label: "HTTP Method as Scope", type: "boolean", defaultValue: false, description: "Add the request method (GET, POST...) to each permission's scopes" },
        { key: "access_denied_redirect_uri", label: "Access Denied Redirect", type: "string", placeholder: "https://example.com/denied", description: "Answer 307 to this URI instead of 403" },
      ],
    },
    {
      title: "Password Grant",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "password_grant_token_generation_incoming_uri", label: "Token URI", type: "string", placeholder: "/api/token", description: "A form POST here (username, password) is answered with a token from Keycloak" },
        { key: "max_req_body_size", label: "Max Body Size", type: "integer", defaultValue: 67108864, min: 1, suffix: "bytes" },
      ],
    },
    {
      title: "Connection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3000, min: 1000, suffix: "ms" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "cache_ttl_seconds", label: "Cache TTL", type: "integer", defaultValue: 86400, min: 1, suffix: "s" },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, min: 1000, suffix: "ms" },
        { key: "keepalive_pool", label: "Pool Size", type: "integer", defaultValue: 5, min: 1 },
      ],
    },
  ],
}

const OIDC_JWT: PluginFormDef = {
  pluginName: "oidc-jwt",
  groups: [
    {
      title: "Identity Provider",
      fields: [
        { key: "provider", label: "Provider", type: "enum", defaultValue: "generic", description: "Where the client, roles and scopes are read from", options: [
          { value: "keycloak", label: "Keycloak" },
          { value: "okta", label: "Okta" },
          { value: "auth0", label: "Auth0" },
          { value: "entra", label: "Microsoft Entra ID" },
          { value: "generic", label: "Generic OIDC" },
        ]},
        { key: "issuer", label: "Issuer", type: "string", placeholder: "https://keycloak.example.com/realms/acme", description: "Tokens must name it in iss; its discovery document gives the keys. Entra: https://login.microsoftonline.com/{tenantid}/v2.0 accepts any tenant" },
        { key: "audience", label: "Audience", type: "string-array", placeholder: "api://orders", description: "Tokens must name one of these in aud" },
        { key: "allowed_tenants", label: "Allowed Tenants", type: "string-array", placeholder: "tenant id", visibleWhen: { field: "provider", value: "entra" } },
      ],
    },
    {
      title: "Authorization",
      collapsible: true,
      defaultOpen: true,
      fields: [
        { key: "required_roles", label: "Required Roles", type: "string-array", description: "Keycloak realm roles, Okta groups, Auth0 permissions, Entra app roles" },
        { key: "required_scopes", label: "Required Scopes", type: "string-array" },
        { key: "consumer_required", label: "Require an Application", type: "boolean", defaultValue: true, description: "The token's client must be an application with an OIDC JWT credential" },
        { key: "anonymous_consumer", label: "Anonymous Application", type: "string", description: "Used when the token is missing or refused" },
        { key: "propagate_auth_header", label: "Send Token Upstream", type: "boolean", defaultValue: true },
      ],
    },
    {
      title: "Claims",
      collapsible: true,
      defaultOpen: false,
      description: "Claims sent upstream as headers: claims_to_headers in the JSON editor, e.g. {\"X-User-ID\": \"sub\"}. Keycloak client roles: required_client_roles.",
      fields: [
        { key: "client_id_claim", label: "Client Claim", type: "string-array", placeholder: "azp", description: "Overrides the provider's (Keycloak azp/aud/client_id, Okta cid, Auth0 azp, Entra azp/appid)" },
        { key: "roles_claim", label: "Roles Claim", type: "string-array", placeholder: "realm_access.roles" },
        { key: "scopes_claim", label: "Scopes Claim", type: "string", placeholder: "scope" },
        { key: "token_types", label: "Token Types (typ)", type: "string-array", placeholder: "Bearer", description: "Keycloak: Bearer, so ID and refresh tokens are refused" },
      ],
    },
    {
      title: "Keys & Connection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "discovery", label: "Discovery URL", type: "string", description: "Instead of the issuer's" },
        { key: "jwks_uri", label: "JWKS URI", type: "string" },
        { key: "public_key", label: "Public Key (PEM)", type: "text" },
        { key: "algorithms", label: "Algorithms", type: "string-array", placeholder: "RS256" },
        { key: "clock_skew", label: "Clock Skew", type: "integer", defaultValue: 0, min: 0, suffix: "s" },
        { key: "jwks_cache_ttl", label: "Keys Cache TTL", type: "integer", defaultValue: 300, min: 1, suffix: "s" },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3000, min: 1, max: 60000, suffix: "ms" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "realm", label: "Realm", type: "string", defaultValue: "oidc", description: "Realm for WWW-Authenticate header" },
      ],
    },
  ],
}

const WOLF_RBAC: PluginFormDef = {
  pluginName: "wolf-rbac",
  groups: [
    {
      title: "Wolf RBAC",
      description: "Wolf server and application ID are configured on the Consumer. The Route or Service only sets the identity header prefix.",
      fields: [
        { key: "header_prefix", label: "Header Prefix", type: "string", defaultValue: "X-", description: "Prefix for the identity headers sent upstream ({prefix}UserId, {prefix}Username, {prefix}Nickname)" },
      ],
    },
  ],
}

const REQUEST_VALIDATION: PluginFormDef = {
  pluginName: "request-validation",
  groups: [
    {
      title: "Request Validation",
      fields: [
        { key: "header_schema", label: "Header Schema (JSON)", type: "json", placeholder: '{"type":"object","required":["Authorization"]}', description: "JSON Schema to validate request headers" },
        { key: "body_schema", label: "Body Schema (JSON)", type: "json", placeholder: '{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}', description: "JSON Schema to validate request body" },
        { key: "rejected_code", label: "Rejected Status Code", type: "integer", defaultValue: 400, min: 200, max: 599 },
        { key: "rejected_msg", label: "Rejected Message", type: "string", placeholder: "Request validation failed" },
      ],
    },
  ],
}

const BODY_TRANSFORMER: PluginFormDef = {
  pluginName: "body-transformer",
  groups: [
    {
      title: "Request Transformation",
      fields: [
        { key: "request.input_format", label: "Input Format", type: "enum", options: [
          { value: "", label: "Auto-detect" },
          { value: "json", label: "JSON" },
          { value: "xml", label: "XML" },
        ]},
        { key: "request.template", label: "Request Template", type: "text", placeholder: '{% if _body.name then %}{"fullName": "{{_body.name}}"}{% end %}', description: "Lua template for request body transformation" },
        { key: "request.template_is_base64", label: "Template is Base64", type: "boolean", defaultValue: false },
      ],
    },
    {
      title: "Response Transformation",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "response.input_format", label: "Input Format", type: "enum", options: [
          { value: "", label: "Auto-detect" },
          { value: "json", label: "JSON" },
          { value: "xml", label: "XML" },
        ]},
        { key: "response.template", label: "Response Template", type: "text", placeholder: '{"result": {{_body.data}}}', description: "Lua template for response body transformation" },
        { key: "response.template_is_base64", label: "Template is Base64", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const SERVERLESS_PRE_FUNCTION: PluginFormDef = {
  pluginName: "serverless-pre-function",
  groups: [
    {
      title: "Lua Functions",
      description: "Custom Lua code executed before built-in plugins. Each function runs in the specified phase.",
      fields: [
        { key: "phase", label: "Execution Phase", type: "enum", defaultValue: "access", options: [
          { value: "rewrite", label: "Rewrite" },
          { value: "access", label: "Access" },
          { value: "header_filter", label: "Header Filter" },
          { value: "body_filter", label: "Body Filter" },
          { value: "log", label: "Log" },
          { value: "before_proxy", label: "Before Proxy" },
        ]},
        { key: "functions", label: "Functions", type: "text", required: true, placeholder: '["return function(conf, ctx) ngx.log(ngx.WARN, \\"hello\\") end"]', description: "Array of Lua function strings to execute" },
      ],
    },
  ],
}

const SERVERLESS_POST_FUNCTION: PluginFormDef = {
  pluginName: "serverless-post-function",
  groups: [
    {
      title: "Lua Functions",
      description: "Custom Lua code executed after built-in plugins. Each function runs in the specified phase.",
      fields: [
        { key: "phase", label: "Execution Phase", type: "enum", defaultValue: "access", options: [
          { value: "rewrite", label: "Rewrite" },
          { value: "access", label: "Access" },
          { value: "header_filter", label: "Header Filter" },
          { value: "body_filter", label: "Body Filter" },
          { value: "log", label: "Log" },
          { value: "before_proxy", label: "Before Proxy" },
        ]},
        { key: "functions", label: "Functions", type: "text", required: true, placeholder: '["return function(conf, ctx) ngx.log(ngx.WARN, \\"hello\\") end"]', description: "Array of Lua function strings to execute" },
      ],
    },
  ],
}

const ELASTICSEARCH_LOGGER: PluginFormDef = {
  pluginName: "elasticsearch-logger",
  groups: [
    {
      title: "Elasticsearch Connection",
      fields: [
        { key: "endpoint_addr", label: "Endpoint URL", type: "string", required: true, placeholder: "http://elasticsearch:9200", description: "Elasticsearch endpoint address" },
        { key: "field.index", label: "Index", type: "string", required: true, defaultValue: "apisix", placeholder: "apisix-logs", description: "Elasticsearch index name" },
        { key: "field.type", label: "Type", type: "string", defaultValue: "collector", placeholder: "collector" },
      ],
    },
    {
      title: "Authentication",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "auth.username", label: "Username", type: "string" },
        { key: "auth.password", label: "Password", type: "password" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 10, suffix: "s" },
        { key: "batch_max_size", label: "Batch Max Size", type: "integer", defaultValue: 1000, min: 1 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const CLICKHOUSE_LOGGER: PluginFormDef = {
  pluginName: "clickhouse-logger",
  groups: [
    {
      title: "ClickHouse Connection",
      fields: [
        { key: "endpoint_addr", label: "Endpoint URL", type: "string", required: true, placeholder: "http://clickhouse:8123", description: "ClickHouse HTTP endpoint" },
        { key: "database", label: "Database", type: "string", required: true, defaultValue: "default" },
        { key: "logtable", label: "Log Table", type: "string", required: true, placeholder: "access_logs", description: "Enter a table or database.table. Quote each name with backticks or double quotes if needed. A missing or invalid table name makes the route return 503." },
        { key: "user", label: "Username", type: "string", required: true, defaultValue: "default" },
        { key: "password", label: "Password", type: "password" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s" },
        { key: "batch_max_size", label: "Batch Max Size", type: "integer", defaultValue: 1000, min: 1 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const SKYWALKING: PluginFormDef = {
  pluginName: "skywalking",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "sample_ratio", label: "Sample Ratio", type: "number", required: true, defaultValue: 1, min: 0.00001, max: 1, step: 0.01, description: "Sampling rate (0-1)" },
      ],
    },
  ],
}

const DATADOG: PluginFormDef = {
  pluginName: "datadog",
  groups: [
    {
      title: "Configuration",
      fields: [
        { key: "prefer_name", label: "Prefer Route Name", type: "boolean", defaultValue: true, description: "Use route name instead of ID in metrics tags" },
      ],
    },
  ],
}

const AWS_LAMBDA: PluginFormDef = {
  pluginName: "aws-lambda",
  groups: [
    {
      title: "Lambda Configuration",
      fields: [
        { key: "function_uri", label: "Function URI", type: "string", required: true, placeholder: "https://lambda.us-east-1.amazonaws.com/2015-03-31/functions/my-func/invocations", description: "Full Lambda invocation URL" },
        { key: "authorization.iam.accesskey", label: "Access Key", type: "password", required: true, description: "AWS IAM access key" },
        { key: "authorization.iam.secretkey", label: "Secret Key", type: "password", required: true, description: "AWS IAM secret key" },
        { key: "authorization.iam.aws_region", label: "AWS Region", type: "string", defaultValue: "us-east-1", placeholder: "us-east-1" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3000, suffix: "ms" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, suffix: "ms" },
        { key: "keepalive_pool", label: "Keepalive Pool Size", type: "integer", defaultValue: 5 },
      ],
    },
  ],
}

const AZURE_FUNCTIONS: PluginFormDef = {
  pluginName: "azure-functions",
  groups: [
    {
      title: "Azure Functions",
      fields: [
        { key: "function_uri", label: "Function URI", type: "string", required: true, placeholder: "https://my-app.azurewebsites.net/api/my-func", description: "Azure Functions HTTP trigger URL" },
        { key: "authorization.apikey", label: "API Key", type: "password", description: "Azure function key for authentication" },
        { key: "authorization.clientid", label: "Client ID", type: "string", description: "Azure AD client ID for OAuth" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3000, suffix: "ms" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

// --- Additional Authentication Plugins ---

const LDAP_AUTH: PluginFormDef = {
  pluginName: "ldap-auth",
  groups: [
    {
      title: "LDAP Server",
      fields: [
        { key: "ldap_uri", label: "LDAP URI", type: "string", required: true, placeholder: "ldap://ldap.example.com:389", description: "URI of the LDAP server" },
        { key: "base_dn", label: "Base DN", type: "string", required: true, placeholder: "ou=users,dc=example,dc=org", description: "Base distinguished name for searches" },
        { key: "uid", label: "UID Attribute", type: "string", defaultValue: "cn", description: "LDAP attribute used as username" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "use_tls", label: "Use TLS", type: "boolean", defaultValue: false },
        { key: "tls_verify", label: "Verify TLS", type: "boolean", defaultValue: false, description: "Verify server certificate when TLS is enabled" },
        { key: "realm", label: "Realm", type: "string", defaultValue: "ldap", description: "Realm for WWW-Authenticate header" },
        { key: "hide_credentials", label: "Hide Credentials", type: "boolean", defaultValue: false, description: "Remove the Authorization header (the directory password) before proxying" },
      ],
    },
  ],
}

const AUTHZ_CASBIN: PluginFormDef = {
  pluginName: "authz-casbin",
  groups: [
    {
      title: "Casbin Configuration",
      fields: [
        { key: "username", label: "Username Header", type: "string", required: true, placeholder: "X-User", description: "Request header containing the username (subject)" },
        { key: "model", label: "Model", type: "text", required: true, placeholder: "[request_definition]\nr = sub, obj, act\n[policy_definition]\np = sub, obj, act\n[role_definition]\ng = _, _\n[policy_effect]\ne = some(where (p.eft == allow))\n[matchers]\nm = g(r.sub, p.sub) && r.obj == p.obj && r.act == p.act", description: "Casbin model configuration (ACL/RBAC/ABAC)" },
        { key: "policy", label: "Policy", type: "text", required: true, placeholder: "p, admin, /*, GET\np, admin, /*, POST", description: "Casbin policy rules" },
      ],
    },
  ],
}

const AUTHZ_CASDOOR: PluginFormDef = {
  pluginName: "authz-casdoor",
  groups: [
    {
      title: "Casdoor Server",
      fields: [
        { key: "endpoint_addr", label: "Casdoor URL", type: "string", required: true, placeholder: "https://casdoor.example.com", description: "Casdoor server URL (no trailing slash)" },
        { key: "client_id", label: "Client ID", type: "string", required: true },
        { key: "client_secret", label: "Client Secret", type: "password", required: true },
        { key: "callback_url", label: "Callback URL", type: "string", required: true, placeholder: "https://api.example.com/callback", description: "OAuth2 callback URL (must be part of route URI)" },
      ],
    },
  ],
}

const CAS_AUTH: PluginFormDef = {
  pluginName: "cas-auth",
  groups: [
    {
      title: "CAS Server",
      fields: [
        { key: "idp_uri", label: "CAS Server URI", type: "string", required: true, placeholder: "https://cas.example.com/cas", description: "Central Authentication Service endpoint" },
        { key: "cas_callback_uri", label: "Callback URI", type: "string", required: true, placeholder: "/cas/callback", description: "Redirect URI from CAS after login/logout" },
        { key: "logout_uri", label: "Logout URI", type: "string", required: true, placeholder: "/cas/logout", description: "URI to trigger CAS logout" },
      ],
    },
    {
      title: "Session Cookie",
      fields: [
        { key: "cookie.secret", label: "Cookie Secret", type: "password", required: true, placeholder: "At least 32 characters", description: "Secret used to sign the session cookie (minimum 32 characters). Supports secret reference." },
        { key: "cookie.secure", label: "Secure Cookie", type: "boolean", defaultValue: true, description: "Only send the cookie over HTTPS" },
        { key: "cookie.samesite", label: "SameSite", type: "enum", defaultValue: "Lax", options: [
          { value: "Lax", label: "Lax" },
          { value: "None", label: "None" },
        ]},
      ],
    },
  ],
}

const OPA: PluginFormDef = {
  pluginName: "opa",
  groups: [
    {
      title: "OPA Server",
      fields: [
        { key: "host", label: "OPA Host", type: "string", required: true, placeholder: "http://opa:8181", description: "OPA service endpoint" },
        { key: "policy", label: "Policy Path", type: "string", required: true, placeholder: "example/allow", description: "OPA policy path (package/decision)" },
      ],
    },
    {
      title: "Request Context",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "send_headers_upstream", label: "Headers Upstream", type: "string-array", placeholder: "X-User-ID", description: "Headers of the policy's result sent upstream when allowed" },
        { key: "with_route", label: "Send Route Info", type: "boolean", defaultValue: false, description: "Include route data in OPA request" },
        { key: "with_service", label: "Send Service Info", type: "boolean", defaultValue: false, description: "Include service data in OPA request" },
        { key: "with_consumer", label: "Send Consumer Info", type: "boolean", defaultValue: false, description: "Send consumer metadata, including labels and group ID. Keep secrets out of labels and descriptions." },
      ],
    },
    {
      title: "Connection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3000, suffix: "ms", min: 1, max: 60000 },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, suffix: "ms", min: 1000 },
        { key: "keepalive_pool", label: "Pool Size", type: "integer", defaultValue: 5, min: 1 },
      ],
    },
  ],
}

// --- Additional Security Plugins ---

const UA_RESTRICTION: PluginFormDef = {
  pluginName: "ua-restriction",
  groups: [
    {
      title: "User-Agent Filter",
      fields: [
        { key: "_mode", label: "Mode", type: "enum", defaultValue: "allowlist", options: [
          { value: "allowlist", label: "Allowlist (permit only matching)" },
          { value: "denylist", label: "Denylist (block matching)" },
        ]},
        { key: "allowlist", label: "Allowed Patterns", type: "string-array", placeholder: "Mozilla.*", description: "Regex patterns for allowed User-Agents", visibleWhen: { field: "_mode", value: "allowlist" } },
        { key: "denylist", label: "Blocked Patterns", type: "string-array", placeholder: "curl.*|wget.*", description: "Regex patterns for blocked User-Agents", visibleWhen: { field: "_mode", value: "denylist" } },
        { key: "bypass_missing", label: "Bypass Missing", type: "boolean", defaultValue: false, description: "Allow requests without User-Agent header" },
        { key: "message", label: "Rejection Message", type: "string", defaultValue: "Not allowed", placeholder: "Not allowed" },
      ],
    },
  ],
}

const REFERER_RESTRICTION: PluginFormDef = {
  pluginName: "referer-restriction",
  groups: [
    {
      title: "Referer Filter",
      fields: [
        { key: "_mode", label: "Mode", type: "enum", defaultValue: "whitelist", options: [
          { value: "whitelist", label: "Whitelist (allow only)" },
          { value: "blacklist", label: "Blacklist (deny only)" },
        ]},
        { key: "whitelist", label: "Allowed Referers", type: "string-array", placeholder: "*.example.com", description: "Hostnames to allow (supports * wildcard)", visibleWhen: { field: "_mode", value: "whitelist" } },
        { key: "blacklist", label: "Blocked Referers", type: "string-array", placeholder: "*.spam.com", description: "Hostnames to block (supports * wildcard)", visibleWhen: { field: "_mode", value: "blacklist" } },
        { key: "bypass_missing", label: "Bypass Missing", type: "boolean", defaultValue: false, description: "Allow requests without Referer header" },
        { key: "message", label: "Rejection Message", type: "string", defaultValue: "Your referer host is not allowed" },
      ],
    },
  ],
}

// --- Additional Traffic Plugins ---

const WORKFLOW: PluginFormDef = {
  pluginName: "workflow",
  groups: [
    {
      title: "Workflow Rules",
      description: "Define conditional actions using lua-resty-expr matching rules. Each rule has a 'case' (match condition) and 'actions' (what to do).",
      fields: [
        { key: "rules", label: "Rules (JSON)", type: "json", required: true, placeholder: `[
  {
    "case": [["uri", "==", "/blocked"]],
    "actions": [["return", {"code": 403}]]
  },
  {
    "case": [["uri", "~=", "^/api/"]],
    "actions": [["limit-count", {"count": 100, "time_window": 60, "rejected_code": 429}]]
  }
]`, description: "Array of {case, actions} rules. Actions: return, limit-count, limit-conn" },
      ],
    },
  ],
}

// --- Additional Transformation Plugins ---

const GZIP: PluginFormDef = {
  pluginName: "gzip",
  groups: [
    {
      title: "Compression Settings",
      fields: [
        { key: "types", label: "MIME Types", type: "string-array", placeholder: "text/html", description: "MIME types to compress (use * for all)" },
        { key: "min_length", label: "Min Length", type: "integer", defaultValue: 20, min: 1, suffix: "bytes", description: "Minimum response size to compress" },
        { key: "comp_level", label: "Compression Level", type: "integer", defaultValue: 1, min: 1, max: 9, description: "1 = fastest, 9 = best compression" },
      ],
    },
    {
      title: "Advanced",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "http_version", label: "HTTP Version", type: "enum", defaultValue: "1.1", options: [
          { value: "1.1", label: "HTTP/1.1" },
          { value: "1.0", label: "HTTP/1.0" },
        ]},
        { key: "vary", label: "Add Vary Header", type: "boolean", defaultValue: false, description: "Add Vary: Accept-Encoding header" },
        { key: "buffers.number", label: "Buffer Count", type: "integer", defaultValue: 32, min: 1 },
        { key: "buffers.size", label: "Buffer Size", type: "integer", defaultValue: 4096, min: 1, suffix: "bytes" },
      ],
    },
  ],
}

const GRPC_WEB: PluginFormDef = {
  pluginName: "grpc-web",
  groups: [
    {
      title: "gRPC-Web",
      fields: [
        { key: "cors_allow_headers", label: "CORS Allow Headers", type: "string", defaultValue: "content-type,x-grpc-web,x-user-agent", description: "Headers a browser may send, answered to preflight requests (comma-separated)" },
        { key: "max_req_body_size", label: "Max Request Size", type: "integer", defaultValue: 67108864, min: 1, suffix: "bytes", description: "Larger requests are refused with 400" },
      ],
    },
  ],
}

const OPENWHISK: PluginFormDef = {
  pluginName: "openwhisk",
  groups: [
    {
      title: "OpenWhisk Action",
      fields: [
        { key: "api_host", label: "API Host", type: "string", required: true, placeholder: "https://openwhisk.example.com", description: "OpenWhisk API endpoint" },
        { key: "service_token", label: "Service Token", type: "password", required: true, placeholder: "user:password", description: "Authentication credentials (user:pass format)" },
        { key: "namespace", label: "Namespace", type: "string", required: true, placeholder: "guest" },
        { key: "action", label: "Action", type: "string", required: true, placeholder: "hello", description: "OpenWhisk action to invoke" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "result", label: "Result Only", type: "boolean", defaultValue: true, description: "Return only the action result (not metadata)" },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 60000, suffix: "ms", min: 1, max: 60000 },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, suffix: "ms", min: 1000 },
        { key: "keepalive_pool", label: "Pool Size", type: "integer", defaultValue: 5, min: 1 },
      ],
    },
  ],
}

// --- Additional Observability Plugins ---

const SKYWALKING_LOGGER: PluginFormDef = {
  pluginName: "skywalking-logger",
  groups: [
    {
      title: "SkyWalking OAP",
      fields: [
        { key: "endpoint_addr", label: "OAP Endpoint", type: "string", required: true, placeholder: "http://skywalking-oap:12800/v3/logs", description: "SkyWalking OAP server log endpoint" },
        { key: "service_name", label: "Service Name", type: "string", defaultValue: "fuseone-gateway", placeholder: "fuseone-gateway" },
        { key: "service_instance_name", label: "Instance Name", type: "string", defaultValue: "fuseone-gateway-instance" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s" },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const TCP_LOGGER: PluginFormDef = {
  pluginName: "tcp-logger",
  groups: [
    {
      title: "TCP Server",
      fields: [
        { key: "host", label: "Host", type: "string", required: true, placeholder: "log-server.example.com" },
        { key: "port", label: "Port", type: "integer", required: true, min: 1, max: 65535 },
        { key: "tls", label: "Use TLS", type: "boolean", defaultValue: false },
        { key: "tls_options", label: "TLS Server Name", type: "string", placeholder: "log-server.example.com", description: "Name sent in the TLS handshake and checked with Verify TLS" },
        { key: "ssl_verify", label: "Verify TLS", type: "boolean", defaultValue: false, description: "Check the server certificate (chain to a public root and name). Recommended when TLS is on" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 1000, suffix: "ms", min: 1 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const UDP_LOGGER: PluginFormDef = {
  pluginName: "udp-logger",
  groups: [
    {
      title: "UDP Server",
      fields: [
        { key: "host", label: "Host", type: "string", required: true, placeholder: "log-server.example.com" },
        { key: "port", label: "Port", type: "integer", required: true, min: 1, max: 65535 },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s", min: 1 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const ROCKETMQ_LOGGER: PluginFormDef = {
  pluginName: "rocketmq-logger",
  groups: [
    {
      title: "RocketMQ Connection",
      fields: [
        { key: "nameserver_list", label: "Nameservers (JSON)", type: "json", required: true, placeholder: '{"host:port": "rocketmq:9876"}', description: "RocketMQ nameserver addresses" },
        { key: "topic", label: "Topic", type: "string", required: true, placeholder: "apisix-logs" },
        { key: "key", label: "Message Key", type: "string", placeholder: "route_id" },
        { key: "tag", label: "Message Tag", type: "string" },
      ],
    },
    {
      title: "ACL Authentication",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "access_key", label: "Access Key", type: "string" },
        { key: "secret_key", label: "Secret Key", type: "password" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "use_tls", label: "Use TLS", type: "boolean", defaultValue: false },
        { key: "ssl_verify", label: "Verify TLS", type: "boolean", defaultValue: false, description: "Check each broker certificate (chain to a public root and the address name). Recommended when TLS is on" },
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 3, suffix: "s", min: 1 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const GOOGLE_CLOUD_LOGGING: PluginFormDef = {
  pluginName: "google-cloud-logging",
  groups: [
    {
      title: "Google Cloud Credentials",
      fields: [
        { key: "auth_config.client_email", label: "Service Account Email", type: "string", required: true, placeholder: "sa@project.iam.gserviceaccount.com" },
        { key: "auth_config.private_key", label: "Private Key", type: "password", required: true, description: "PEM private key from service account JSON" },
        { key: "auth_config.project_id", label: "Project ID", type: "string", required: true, placeholder: "my-gcp-project" },
      ],
    },
    {
      title: "Logging Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "auth_config.token_uri", label: "Token URI", type: "string", defaultValue: "https://oauth2.googleapis.com/token" },
        { key: "log_id", label: "Log ID", type: "string", defaultValue: "apisix.apache.org%2Flogs" },
        { key: "resource.type", label: "Resource Type", type: "string", defaultValue: "global" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

const SPLUNK_HEC_LOGGING: PluginFormDef = {
  pluginName: "splunk-hec-logging",
  groups: [
    {
      title: "Splunk HEC",
      fields: [
        { key: "endpoint.uri", label: "HEC Endpoint URI", type: "string", required: true, placeholder: "https://splunk:8088/services/collector", description: "Splunk HTTP Event Collector endpoint" },
        { key: "endpoint.token", label: "HEC Token", type: "password", required: true, description: "Splunk HEC authentication token" },
        { key: "endpoint.channel", label: "Channel", type: "string", description: "HEC data channel identifier" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "endpoint.timeout", label: "Timeout", type: "integer", defaultValue: 10, suffix: "s" },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "batch_max_size", label: "Batch Max Size", type: "integer", defaultValue: 1000, min: 1 },
      ],
    },
  ],
}

const LOGGLY: PluginFormDef = {
  pluginName: "loggly",
  groups: [
    {
      title: "Loggly",
      fields: [
        { key: "customer_token", label: "Customer Token", type: "password", required: true, description: "Loggly customer token for log ingestion" },
        { key: "severity", label: "Severity", type: "enum", defaultValue: "INFO", options: [
          { value: "DEBUG", label: "DEBUG" },
          { value: "INFO", label: "INFO" },
          { value: "NOTICE", label: "NOTICE" },
          { value: "WARNING", label: "WARNING" },
          { value: "ERR", label: "ERR" },
          { value: "CRIT", label: "CRIT" },
          { value: "ALERT", label: "ALERT" },
          { value: "EMERG", label: "EMERG" },
        ]},
        { key: "tags", label: "Tags", type: "string-array", placeholder: "gateway", description: "Tags for filtering in Loggly" },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const SLS_LOGGER: PluginFormDef = {
  pluginName: "sls-logger",
  groups: [
    {
      title: "Alibaba Cloud SLS",
      fields: [
        { key: "host", label: "SLS Endpoint", type: "string", required: true, placeholder: "cn-hangzhou.log.aliyuncs.com" },
        { key: "port", label: "Port", type: "integer", required: true, defaultValue: 10009, min: 1, max: 65535 },
        { key: "project", label: "Project", type: "string", required: true, placeholder: "my-project" },
        { key: "logstore", label: "Logstore", type: "string", required: true, placeholder: "my-logstore" },
      ],
    },
    {
      title: "Credentials",
      fields: [
        { key: "access_key_id", label: "Access Key ID", type: "password", required: true },
        { key: "access_key_secret", label: "Access Key Secret", type: "password", required: true },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const TENCENT_CLOUD_CLS: PluginFormDef = {
  pluginName: "tencent-cloud-cls",
  groups: [
    {
      title: "Tencent Cloud CLS",
      fields: [
        { key: "cls_host", label: "CLS API Host", type: "string", required: true, placeholder: "ap-guangzhou.cls.tencentcs.com", description: "CLS regional API host" },
        { key: "cls_topic", label: "Topic ID", type: "string", required: true, description: "CLS topic identifier" },
      ],
    },
    {
      title: "Credentials",
      fields: [
        { key: "secret_id", label: "Secret ID", type: "password", required: true },
        { key: "secret_key", label: "Secret Key", type: "password", required: true },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "sample_ratio", label: "Sample Ratio", type: "number", defaultValue: 1, min: 0.00001, max: 1, step: 0.01 },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

const FILE_LOGGER: PluginFormDef = {
  pluginName: "file-logger",
  groups: [
    {
      title: "File Logger",
      fields: [
        { key: "path", label: "Log File Path", type: "string", required: true, placeholder: "/var/log/apisix/access.log", description: "Absolute path to the log file" },
        { key: "include_req_body", label: "Include Request Body", type: "boolean", defaultValue: false },
        { key: "include_resp_body", label: "Include Response Body", type: "boolean", defaultValue: false },
      ],
    },
  ],
}

// --- AI Gateway Plugins ---

const AI_PROVIDER_OPTIONS = [
  { value: "openai", label: "OpenAI" },
  { value: "deepseek", label: "DeepSeek" },
  { value: "anthropic", label: "Anthropic (Claude)" },
  { value: "gemini", label: "Google Gemini" },
  { value: "azure-openai", label: "Azure OpenAI" },
  { value: "vertex-ai", label: "Google Vertex AI" },
  { value: "bedrock", label: "Amazon Bedrock" },
  { value: "openrouter", label: "OpenRouter" },
  { value: "aimlapi", label: "AI/ML API" },
  { value: "openai-compatible", label: "OpenAI-Compatible" },
]

const AI_PROXY: PluginFormDef = {
  pluginName: "ai-proxy",
  groups: [
    {
      title: "LLM Provider",
      fields: [
        { key: "provider", label: "Provider", type: "enum", required: true, options: AI_PROVIDER_OPTIONS, description: "LLM service provider" },
        { key: "options.model", label: "Model", type: "string", placeholder: "gpt-4o, deepseek-chat, claude-sonnet-4-20250514...", description: "Overrides the model the client asks for" },
        { key: "override.endpoint", label: "Endpoint", type: "string", placeholder: "https://my-resource.openai.azure.com/openai/deployments/my-model/chat/completions?api-version=2024-02-01", description: "Required for Azure OpenAI and OpenAI-compatible servers (vLLM, Ollama...). A path here replaces the provider's." },
        { key: "override.llm_options.max_tokens", label: "Max Tokens", type: "integer", min: 1, description: "Caps the tokens of every answer (max_completion_tokens for OpenAI)" },
      ],
    },
    {
      title: "Authentication",
      description: "Sent to the provider on every request, over the client's own headers.",
      fields: [
        { key: "auth.header.Authorization", label: "Authorization Header", type: "password", description: "e.g. Bearer sk-xxx (OpenAI, DeepSeek, OpenRouter...)" },
        { key: "auth.header.api-key", label: "api-key Header", type: "password", description: "Azure OpenAI" },
        { key: "auth.header.x-api-key", label: "x-api-key Header", type: "password", description: "Anthropic (clients send anthropic-version themselves)" },
      ],
    },
    {
      title: "Vertex AI",
      collapsible: true,
      defaultOpen: false,
      visibleWhen: { field: "provider", value: "vertex-ai" },
      fields: [
        { key: "provider_conf.project_id", label: "GCP Project ID", type: "string", description: "With the region, or an Endpoint above instead" },
        { key: "provider_conf.region", label: "GCP Region", type: "string", placeholder: "us-central1" },
        { key: "auth.gcp.service_account_json", label: "Service Account JSON", type: "password", description: "GCP service account key JSON content. To use the gateway's GCP_SERVICE_ACCOUNT variable instead, set auth.gcp to {} in the JSON tab" },
        { key: "auth.gcp.max_ttl", label: "Token Max TTL", type: "integer", suffix: "s", min: 1, description: "Caps how long an access token is reused" },
      ],
    },
    {
      title: "Bedrock",
      collapsible: true,
      defaultOpen: false,
      visibleWhen: { field: "provider", value: "bedrock" },
      description: "Requests are signed with AWS Signature V4 (Converse API). Set the model ID in Model above.",
      fields: [
        { key: "provider_conf.region", label: "AWS Region", type: "string", required: true, placeholder: "us-east-1" },
        { key: "auth.aws.access_key_id", label: "Access Key ID", type: "password", required: true },
        { key: "auth.aws.secret_access_key", label: "Secret Access Key", type: "password", required: true },
        { key: "auth.aws.session_token", label: "Session Token", type: "password", description: "For temporary credentials" },
      ],
    },
    {
      title: "Limits",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "max_req_body_size", label: "Max Request Body", type: "integer", defaultValue: 67108864, suffix: "bytes", min: 1, description: "Larger requests are refused with 413" },
        { key: "max_stream_duration_ms", label: "Max Stream Duration", type: "integer", suffix: "ms", min: 1, description: "Ends a streamed answer that runs longer" },
        { key: "max_response_bytes", label: "Max Response Size", type: "integer", suffix: "bytes", min: 1, description: "Ends an answer that grows larger" },
      ],
    },
    {
      title: "Connection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 30000, suffix: "ms", min: 1, max: 600000, description: "To connect, send and read, each" },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, suffix: "ms", min: 1000 },
        { key: "keepalive_pool", label: "Pool Size", type: "integer", defaultValue: 30, min: 1 },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

const AI_PROXY_MULTI: PluginFormDef = {
  pluginName: "ai-proxy-multi",
  groups: [
    {
      title: "LLM Instances",
      description: "Set the instances in the JSON tab: instances, a list of {name, provider, weight, priority, auth, options, override}. Higher priorities are tried first; weights share the traffic within a priority. An instance may carry checks (an active health check, like an upstream's): unhealthy instances are skipped while another one is healthy.",
      fields: [],
    },
    {
      title: "Load Balancing",
      description: "The semantic algorithm sends each prompt to the instance whose examples it resembles most. Set semantic_opts (embeddings, threshold, fallback) and each instance's examples in the JSON tab.",
      fields: [
        { key: "balancer.algorithm", label: "Algorithm", type: "enum", defaultValue: "roundrobin", options: [
          { value: "roundrobin", label: "Round Robin" },
          { value: "chash", label: "Consistent Hashing" },
          { value: "semantic", label: "Semantic (by prompt meaning)" },
        ]},
        { key: "balancer.hash_on", label: "Hash On", type: "enum", defaultValue: "vars", visibleWhen: { field: "balancer.algorithm", value: "chash" }, options: [
          { value: "vars", label: "Variable" },
          { value: "header", label: "Header" },
          { value: "cookie", label: "Cookie" },
          { value: "consumer", label: "Consumer" },
          { value: "vars_combinations", label: "Variable combination" },
        ]},
        { key: "balancer.key", label: "Hash Key", type: "string", placeholder: "remote_addr", visibleWhen: { field: "balancer.algorithm", value: "chash" } },
      ],
    },
    {
      title: "Fallback",
      description: "Statuses that move to the next instance (fallback_http_statuses, a list of codes) go in the JSON tab.",
      fields: [
        { key: "fallback_strategy", label: "Fallback Strategy", type: "enum", options: [
          { value: "instance_health_and_rate_limiting", label: "Skip instances out of token budget" },
          { value: "http_429", label: "HTTP 429 (Too Many Requests)" },
          { value: "http_5xx", label: "HTTP 5xx (Server Error)" },
        ], description: "When to move to the next LLM instance" },
        { key: "max_retries", label: "Max Retries", type: "integer", min: 0, description: "Unset: every instance may be tried" },
        { key: "retry_on_failure_within_ms", label: "Retry Only Within", type: "integer", suffix: "ms", min: 1, description: "No retry after an attempt that failed slower than this" },
      ],
    },
    {
      title: "Limits",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "max_req_body_size", label: "Max Request Body", type: "integer", defaultValue: 67108864, suffix: "bytes", min: 1, description: "Larger requests are refused with 413" },
        { key: "max_stream_duration_ms", label: "Max Stream Duration", type: "integer", suffix: "ms", min: 1, description: "Ends a streamed answer that runs longer" },
        { key: "max_response_bytes", label: "Max Response Size", type: "integer", suffix: "bytes", min: 1, description: "Ends an answer that grows larger" },
      ],
    },
    {
      title: "Connection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 30000, suffix: "ms", min: 1, max: 600000, description: "To connect, send and read, each" },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "keepalive_timeout", label: "Keepalive Timeout", type: "integer", defaultValue: 60000, suffix: "ms", min: 1000 },
        { key: "keepalive_pool", label: "Pool Size", type: "integer", defaultValue: 30, min: 1 },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

const AI_PROMPT_GUARD: PluginFormDef = {
  pluginName: "ai-prompt-guard",
  groups: [
    {
      title: "Matching Behavior",
      fields: [
        { key: "match_all_roles", label: "Match All Roles", type: "boolean", defaultValue: false, description: "Check prompts from all roles, not just 'user'" },
        { key: "match_all_conversation_history", label: "Match Full History", type: "boolean", defaultValue: false, description: "Check every message, not just the last" },
        { key: "fail_mode", label: "Unreadable Requests", type: "enum", defaultValue: "skip", options: [
          { value: "skip", label: "Let through" },
          { value: "warn", label: "Let through and log" },
          { value: "error", label: "Refuse (400)" },
        ], description: "Requests that are not JSON or not an AI protocol" },
        { key: "max_req_body_size", label: "Max Request Body", type: "integer", defaultValue: 67108864, suffix: "bytes", min: 1 },
      ],
    },
    {
      title: "Allow Patterns",
      description: "Regex patterns the prompt must match (at least one). Case-sensitive. Leave empty to allow all.",
      fields: [
        { key: "allow_patterns", label: "Allow Patterns", type: "string-array", description: "Prompt must match at least one pattern to proceed" },
      ],
    },
    {
      title: "Deny Patterns",
      description: "Regex patterns that cause the request to be rejected. Case-sensitive: use (?i) to ignore case.",
      fields: [
        { key: "deny_patterns", label: "Deny Patterns", type: "string-array", description: "If any pattern matches, the request is rejected" },
      ],
    },
  ],
}

const AI_PROMPT_DECORATOR: PluginFormDef = {
  pluginName: "ai-prompt-decorator",
  groups: [
    {
      title: "Prompts",
      description: "Set the messages in the JSON tab: prepend and append, lists of {role: system | user | assistant, content}. They are added before and after the client's messages.",
      fields: [
        { key: "max_req_body_size", label: "Max Request Body", type: "integer", defaultValue: 67108864, suffix: "bytes", min: 1 },
      ],
    },
  ],
}

const AI_PROMPT_TEMPLATE: PluginFormDef = {
  pluginName: "ai-prompt-template",
  groups: [
    {
      title: "Templates",
      description: "Set the templates in the JSON tab: templates, a list of {name, template: {model, messages}}. Clients send template_name and the fields the template uses: {{field}} is escaped, {*field*} is raw. The rendered template replaces the request body.",
      fields: [
        { key: "max_req_body_size", label: "Max Request Body", type: "integer", defaultValue: 67108864, suffix: "bytes", min: 1 },
      ],
    },
  ],
}

const AI_REQUEST_REWRITE: PluginFormDef = {
  pluginName: "ai-request-rewrite",
  groups: [
    {
      title: "Rewrite Prompt",
      fields: [
        { key: "prompt", label: "Prompt", type: "text", required: true, placeholder: "You are a helpful assistant. Rewrite the user request to be more specific and structured.", description: "System prompt sent to the LLM to transform the request" },
      ],
    },
    {
      title: "LLM Provider",
      fields: [
        { key: "provider", label: "Provider", type: "enum", required: true, options: AI_PROVIDER_OPTIONS, description: "LLM service used for rewriting" },
        { key: "options.model", label: "Model", type: "string", placeholder: "gpt-4o-mini, deepseek-chat...", description: "Model name" },
        { key: "override.endpoint", label: "Custom Endpoint", type: "string", placeholder: "https://my-llm.example.com/v1", visibleWhen: { field: "provider", value: "openai-compatible" } },
      ],
    },
    {
      title: "Authentication",
      fields: [
        { key: "auth.header.Authorization", label: "Authorization Header", type: "password", description: "e.g. Bearer sk-xxx" },
        { key: "auth.header.api-key", label: "API Key Header", type: "password", description: "For providers using api-key header" },
      ],
    },
    {
      title: "Connection",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 30000, suffix: "ms", min: 1, max: 60000 },
        { key: "keepalive", label: "Keepalive", type: "boolean", defaultValue: true },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

const AI_RATE_LIMITING: PluginFormDef = {
  pluginName: "ai-rate-limiting",
  groups: [
    {
      title: "Token Budget",
      description: "One budget shared by the route's instances. Budgets per instance (instances: a list of {name, limit, time_window}) or per key (rules: a list of {count, time_window, key}) go in the JSON tab.",
      fields: [
        { key: "limit", label: "Token Limit", type: "integer", min: 1, description: "Tokens allowed per time window" },
        { key: "time_window", label: "Time Window", type: "integer", min: 1, suffix: "seconds", description: "Time interval for the token limit" },
        { key: "limit_strategy", label: "Limit Strategy", type: "enum", defaultValue: "total_tokens", options: [
          { value: "total_tokens", label: "Total Tokens" },
          { value: "prompt_tokens", label: "Prompt Tokens Only" },
          { value: "completion_tokens", label: "Completion Tokens Only" },
          { value: "expression", label: "Expression" },
        ], description: "Which tokens count against the limit" },
        { key: "cost_expr", label: "Cost Expression", type: "string", placeholder: "input_tokens + output_tokens * 4", visibleWhen: { field: "limit_strategy", value: "expression" }, description: "Over the provider's usage fields (nested ones as parent__child); abs, ceil, floor, max and min are available" },
      ],
    },
    {
      title: "Response",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "rejected_code", label: "Rejected Status Code", type: "integer", defaultValue: 503, min: 200, max: 599, description: "HTTP status code when the budget is spent" },
        { key: "rejected_msg", label: "Rejected Message", type: "string", placeholder: "Token quota exceeded", description: "Response body when rejected" },
        { key: "show_limit_quota_header", label: "Show Rate Limit Headers", type: "boolean", defaultValue: true, description: "Include X-AI-RateLimit-* headers in response" },
        { key: "allow_degradation", label: "Allow on Failure", type: "boolean", defaultValue: false, description: "Let requests through when the counter store cannot be reached" },
      ],
    },
    {
      title: "Storage Policy",
      fields: [
        { key: "policy", label: "Policy", type: "enum", defaultValue: "local", options: [
          { value: "local", label: "Local (in-memory)" },
          { value: "redis", label: "Redis" },
          { value: "redis-cluster", label: "Redis Cluster" },
          { value: "redis-sentinel", label: "Redis Sentinel" },
        ]},
      ],
    },
    REDIS_FIELDS,
    REDIS_CLUSTER_FIELDS,
    REDIS_SENTINEL_FIELDS,
  ],
}

const AI_CACHE: PluginFormDef = {
  pluginName: "ai-cache",
  groups: [
    {
      title: "Redis",
      description: "Answers are kept in Redis. The semantic layer needs Redis 8 or Redis Stack (vector search).",
      fields: [
        { key: "redis_host", label: "Host", type: "string", required: true, placeholder: "redis" },
        { key: "redis_port", label: "Port", type: "integer", defaultValue: 6379, min: 1, max: 65535 },
        { key: "redis_username", label: "Username", type: "string" },
        { key: "redis_password", label: "Password", type: "password" },
        { key: "redis_database", label: "Database", type: "integer", defaultValue: 0, min: 0 },
        { key: "redis_timeout", label: "Timeout", type: "integer", defaultValue: 1000, min: 1, suffix: "ms" },
        { key: "redis_ssl", label: "TLS", type: "boolean", defaultValue: false },
      ],
    },
    {
      title: "Exact Cache",
      description: "The same request (prompt, parameters and model) gets the stored answer. Turn on the semantic layer by setting layers to [\"exact\", \"semantic\"] in the JSON tab.",
      fields: [
        { key: "exact.ttl", label: "Keep For", type: "integer", defaultValue: 3600, min: 1, suffix: "s" },
        { key: "max_cache_body_size", label: "Largest Answer Kept", type: "integer", defaultValue: 1048576, min: 0, suffix: "bytes" },
        { key: "cache_headers", label: "Cache Headers", type: "boolean", defaultValue: true, description: "X-AI-Cache-Status, X-AI-Cache-Age and X-AI-Cache-Similarity on answers" },
        { key: "cache_key.share_across_routes", label: "Share Across Routes", type: "boolean", defaultValue: false },
        { key: "cache_key.include_consumer", label: "Per Consumer", type: "boolean", defaultValue: false, description: "Each consumer gets only answers to its own requests" },
        { key: "fail_mode", label: "Without an AI Proxy", type: "enum", defaultValue: "skip", options: [
          { value: "skip", label: "Let it through" },
          { value: "warn", label: "Let it through and log" },
          { value: "error", label: "Refuse it" },
        ]},
      ],
    },
    {
      title: "Semantic Cache",
      description: "Answers a prompt with the answer to a similar one, by OpenAI embeddings. Active only when layers includes \"semantic\".",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "semantic.similarity_threshold", label: "Similarity Threshold", type: "number", defaultValue: 0.95, min: 0, max: 1, step: 0.01 },
        { key: "semantic.ttl", label: "Keep For", type: "integer", defaultValue: 86400, min: 1, suffix: "s" },
        { key: "semantic.match.message_countback", label: "Messages Compared", type: "integer", defaultValue: 1, min: 1, description: "The last user messages whose meaning is compared" },
        { key: "semantic.embedding.openai.model", label: "Embeddings Model", type: "string", placeholder: "text-embedding-3-small" },
        { key: "semantic.embedding.openai.api_key", label: "OpenAI API Key", type: "password" },
        { key: "semantic.embedding.openai.endpoint", label: "Embeddings Endpoint", type: "string", placeholder: "https://api.openai.com/v1/embeddings" },
        { key: "semantic.vector_search.redis.index", label: "Index Name", type: "string", defaultValue: "ai-cache" },
      ],
    },
  ],
}

const AI_RAG: PluginFormDef = {
  pluginName: "ai-rag",
  groups: [
    {
      title: "Embeddings Provider (Azure OpenAI)",
      fields: [
        { key: "embeddings_provider.azure_openai.endpoint", label: "Azure OpenAI Endpoint", type: "string", required: true, placeholder: "https://my-resource.openai.azure.com/openai/deployments/text-embedding-ada-002/embeddings" },
        { key: "embeddings_provider.azure_openai.api_key", label: "Azure OpenAI API Key", type: "password", required: true },
      ],
    },
    {
      title: "Vector Search Provider (Azure AI Search)",
      fields: [
        { key: "vector_search_provider.azure_ai_search.endpoint", label: "Azure AI Search Endpoint", type: "string", required: true, placeholder: "https://my-search.search.windows.net/indexes/my-index/docs/search" },
        { key: "vector_search_provider.azure_ai_search.api_key", label: "Azure AI Search API Key", type: "password", required: true },
      ],
    },
  ],
}

const GUARD_CHECKS = (defaults: { roles: string; mode: "last" | "all"; requestLimit: number; responseLimit: number }): PluginFieldGroup[] => [
  {
    title: "What to Check",
    fields: [
      { key: "check_request", label: "Check Prompts", type: "boolean", defaultValue: true, description: "Check the client's messages before the model sees them" },
      { key: "check_response", label: "Check Answers", type: "boolean", defaultValue: false, description: "Check the model's answer before the client gets it" },
      { key: "request_check_mode", label: "Messages to Check", type: "enum", defaultValue: defaults.mode, options: [
        { value: "last", label: "The last message only" },
        { value: "all", label: "The whole conversation" },
      ]},
      { key: "request_check_length_limit", label: "Prompt Text per Call", type: "integer", defaultValue: defaults.requestLimit, min: 1, description: "Longer prompts are checked in several pieces" },
      { key: "response_check_length_limit", label: "Answer Text per Call", type: "integer", defaultValue: defaults.responseLimit, min: 1 },
    ],
  },
  {
    title: "Streamed Answers",
    description: `Messages checked by default: ${defaults.roles}. Set request_check_roles in the JSON tab to change them.`,
    collapsible: true,
    defaultOpen: false,
    fields: [
      { key: "stream_check_mode", label: "Stream Check", type: "enum", defaultValue: "final_packet", options: [
        { value: "final_packet", label: "At the end (marks the risk in the last event)" },
        { value: "realtime", label: "While it streams (cuts it on a finding)" },
      ]},
      { key: "stream_check_cache_size", label: "Batch Size", type: "integer", defaultValue: 128, min: 1, suffix: "chars", visibleWhen: { field: "stream_check_mode", value: "realtime" } },
      { key: "stream_check_interval", label: "Batch Interval", type: "number", defaultValue: 3, min: 0.1, step: 0.1, suffix: "s", visibleWhen: { field: "stream_check_mode", value: "realtime" } },
    ],
  },
  {
    title: "Refusal and Failures",
    collapsible: true,
    defaultOpen: false,
    fields: [
      { key: "deny_code", label: "Refusal Status", type: "integer", defaultValue: 200, min: 200, max: 599, description: "200 keeps chat clients working: the refusal arrives as the model's answer" },
      { key: "deny_message", label: "Refusal Message", type: "string" },
      { key: "fail_mode", label: "Unsupported Requests", type: "enum", defaultValue: "skip", options: [
        { value: "skip", label: "Let them through" },
        { value: "warn", label: "Let them through and log" },
        { value: "error", label: "Refuse them" },
      ]},
      { key: "timeout", label: "Timeout", type: "integer", defaultValue: 10000, min: 1, suffix: "ms" },
      { key: "ssl_verify", label: "Verify TLS", type: "boolean", defaultValue: true },
    ],
  },
]

const AI_AWS_CONTENT_MODERATION: PluginFormDef = {
  pluginName: "ai-aws-content-moderation",
  groups: [
    {
      title: "AWS Comprehend",
      fields: [
        { key: "comprehend.access_key_id", label: "Access Key ID", type: "password", required: true, description: "AWS IAM access key ID" },
        { key: "comprehend.secret_access_key", label: "Secret Access Key", type: "password", required: true, description: "AWS IAM secret access key" },
        { key: "comprehend.region", label: "AWS Region", type: "string", required: true, placeholder: "us-east-1" },
        { key: "comprehend.endpoint", label: "Custom Endpoint", type: "string", placeholder: "https://comprehend.us-east-1.amazonaws.com", description: "Override default Comprehend endpoint" },
      ],
    },
    {
      title: "Moderation Settings",
      fields: [
        { key: "moderation_threshold", label: "Default Threshold", type: "number", defaultValue: 0.5, min: 0, max: 1, step: 0.05, description: "Global toxicity threshold (0 = most strict, 1 = most permissive)" },
      ],
    },
    {
      title: "Category Thresholds",
      description: "Override the default threshold per category (0-1). Leave empty to use the global threshold.",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "moderation_categories.PROFANITY", label: "Profanity", type: "number", min: 0, max: 1, step: 0.05 },
        { key: "moderation_categories.HATE_SPEECH", label: "Hate Speech", type: "number", min: 0, max: 1, step: 0.05 },
        { key: "moderation_categories.INSULT", label: "Insult", type: "number", min: 0, max: 1, step: 0.05 },
        { key: "moderation_categories.HARASSMENT_OR_ABUSE", label: "Harassment / Abuse", type: "number", min: 0, max: 1, step: 0.05 },
        { key: "moderation_categories.SEXUAL", label: "Sexual Content", type: "number", min: 0, max: 1, step: 0.05 },
        { key: "moderation_categories.VIOLENCE_OR_THREAT", label: "Violence / Threat", type: "number", min: 0, max: 1, step: 0.05 },
      ],
    },
    ...GUARD_CHECKS({ roles: "user, tool, system and assistant", mode: "all", requestLimit: 1000, responseLimit: 1000 }),
  ],
}

const AI_ALIYUN_CONTENT_MODERATION: PluginFormDef = {
  pluginName: "ai-aliyun-content-moderation",
  groups: [
    {
      title: "Aliyun Text Moderation",
      fields: [
        { key: "endpoint", label: "Endpoint", type: "string", required: true, placeholder: "https://green-cip.cn-shanghai.aliyuncs.com" },
        { key: "region_id", label: "Region", type: "string", required: true, placeholder: "cn-shanghai" },
        { key: "access_key_id", label: "Access Key ID", type: "password", required: true },
        { key: "access_key_secret", label: "Access Key Secret", type: "password", required: true },
        { key: "risk_level_bar", label: "Refuse From", type: "enum", defaultValue: "high", options: [
          { value: "none", label: "none" },
          { value: "low", label: "low" },
          { value: "medium", label: "medium" },
          { value: "high", label: "high" },
          { value: "max", label: "max" },
        ], description: "The lowest risk level that is refused" },
        { key: "request_check_service", label: "Prompt Service", type: "string", defaultValue: "llm_query_moderation" },
        { key: "response_check_service", label: "Answer Service", type: "string", defaultValue: "llm_response_moderation" },
      ],
    },
    ...GUARD_CHECKS({ roles: "user", mode: "last", requestLimit: 2000, responseLimit: 5000 }),
  ],
}

const AI_LAKERA_GUARD: PluginFormDef = {
  pluginName: "ai-lakera-guard",
  groups: [
    {
      title: "Lakera Guard",
      fields: [
        { key: "api_key", label: "API Key", type: "password", required: true },
        { key: "project_id", label: "Project ID", type: "string", description: "Applies the project's policy instead of the default one" },
        { key: "lakera_endpoint", label: "Endpoint", type: "string", defaultValue: "https://api.lakera.ai/v2/guard", description: "For a self-hosted Lakera Guard" },
        { key: "direction", label: "Scan", type: "enum", defaultValue: "input", options: [
          { value: "input", label: "Prompts" },
          { value: "output", label: "Answers" },
          { value: "both", label: "Prompts and answers" },
        ]},
        { key: "action", label: "On a Finding", type: "enum", defaultValue: "block", options: [
          { value: "block", label: "Refuse" },
          { value: "alert", label: "Let it through and log" },
        ]},
      ],
    },
    {
      title: "Refusal and Failures",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "deny_code", label: "Refusal Status", type: "integer", defaultValue: 200, min: 200, max: 599, description: "200 keeps chat clients working: the refusal arrives as the model's answer" },
        { key: "request_failure_message", label: "Prompt Refusal", type: "string", defaultValue: "Request blocked by Lakera Guard" },
        { key: "response_failure_message", label: "Answer Refusal", type: "string", defaultValue: "Response blocked by Lakera Guard" },
        { key: "reveal_failure_categories", label: "Name the Findings", type: "boolean", defaultValue: false, description: "Add the detector types to the refusal" },
        { key: "fail_open", label: "Allow When Unreachable", type: "boolean", defaultValue: false, description: "Let requests through when Lakera Guard fails" },
        { key: "fail_mode", label: "Unsupported Requests", type: "enum", defaultValue: "skip", options: [
          { value: "skip", label: "Let them through" },
          { value: "warn", label: "Let them through and log" },
          { value: "error", label: "Refuse them" },
        ]},
        { key: "timeout", label: "Timeout", type: "integer", defaultValue: 5000, min: 1, suffix: "ms" },
        { key: "ssl_verify", label: "Verify TLS", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

// --- FuseOne Custom Plugins ---

// Hints for inherited values stay out of the saved configuration.
const calloutTimeoutHint = (max: number) => (config: FormConfig) =>
  String(Math.min(typeof config.timeout === "number" ? config.timeout : 3000, max))

const HTTP_CALLOUT: PluginFormDef = {
  pluginName: "http-callout",
  groups: [
    {
      title: "External Service",
      fields: [
        { key: "phase", label: "Phase", type: "enum", defaultValue: "request", options: [
          { value: "request", label: "Request (before proxying)" },
          { value: "response", label: "Response (before it is sent)" },
          { value: "log", label: "After the response" },
        ], description: "Request: before proxying. Response: once the upstream answered; templates read $status and $upstream_http_<header>, a refusal replaces the answer and extracted fields become response headers. After the response: in the background, with $response_body; it cannot refuse nor set anything." },
        { key: "uri", label: "Service URL", type: "string", required: true, placeholder: "http://auth-service:8080/validate", description: "URL of the external service to call. Supports $var substitution (e.g., $http_authorization, $request_uri)." },
        { key: "method", label: "HTTP Method", type: "enum", defaultValue: "GET", options: [
          { value: "GET", label: "GET" },
          { value: "POST", label: "POST" },
          { value: "PUT", label: "PUT" },
          { value: "DELETE", label: "DELETE" },
          { value: "PATCH", label: "PATCH" },
          { value: "HEAD", label: "HEAD" },
        ]},
        { key: "body", label: "Request Body", type: "text", placeholder: "{\"token\": \"$http_authorization\"}", description: "Body to send with the callout. Supports $var substitution from the original request." },
        { key: "timeout", label: "Default Timeout", type: "integer", placeholder: "3000", suffix: "ms", min: 100, max: 60000, description: "Used for each blank timeout below. Connection and send are capped at 30000 ms." },
        { key: "connect_timeout", label: "Connection Timeout", type: "integer", placeholderFrom: calloutTimeoutHint(30000), suffix: "ms", min: 100, max: 30000, description: "Maximum time to establish the connection." },
        { key: "read_timeout", label: "Read Timeout", type: "integer", placeholderFrom: calloutTimeoutHint(60000), suffix: "ms", min: 100, max: 60000, description: "Maximum wait between reads." },
        { key: "send_timeout", label: "Send Timeout", type: "integer", placeholderFrom: calloutTimeoutHint(30000), suffix: "ms", min: 100, max: 30000, description: "Contributes to the total time limit, the sum of connection, send and read timeouts." },
      ],
    },
    {
      title: "Response Extraction",
      visibleWhen: { field: "phase", notValue: "log" },
      description: "Extract fields from the callout response and inject them as request headers sent to the upstream.",
      collapsible: true,
      defaultOpen: true,
      fields: [
        { key: "variables", label: "Context Variables (JSON)", type: "json", placeholder: "[{\"name\": \"risk_score\", \"source\": \"$.score\"}]", description: "Fields of the JSON answer kept for the plugins after this one, read as $ctx_<name> (e.g. $ctx_risk_score in response-rewrite headers)." },
        { key: "extract", label: "Extraction Rules (JSON)", type: "json", placeholder: "[{\"source\": \"$.user_id\", \"target_header\": \"X-User-Id\"}]", description: "JSON array of extraction rules. Each rule needs a 'source' (JSONPath) and 'target_header' (header name to inject)." },
      ],
    },
    {
      title: "Error Handling",
      visibleWhen: { field: "phase", notValue: "log" },
      description: "3 modes: (1) Default — ignore all errors. (2) Exit on Error — stop on ANY failure. (3) Exit on Status — stop only on specific HTTP codes, connection/timeout errors are ignored.",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "exit_on_error", label: "Exit on Any Error", type: "boolean", defaultValue: false, description: "Stop request on ANY callout failure (connection timeout, HTTP error, etc). Use this when callout availability is critical." },
        { key: "exit_on_status", label: "Exit on Status Codes", type: "integer-array", placeholder: "401", description: "HTTP status codes. Stop ONLY when the callout returns one of these codes. Connection/timeout errors are silently ignored and the flow continues. Useful when the callout is 'best effort' but specific rejection statuses must be honored." },
        { key: "error_status", label: "Error Status Code", type: "integer", defaultValue: 503, min: 400, max: 599, description: "HTTP status code returned to the client when the callout triggers an exit." },
        { key: "error_message", label: "Error Message", type: "string", defaultValue: "External service unavailable", description: "Error message returned to the client when the callout triggers an exit." },
        { key: "error_condition", label: "Error Condition (JSON)", type: "json", placeholder: "[[\"$.decision\", \"==\", \"deny\"]]", visibleWhen: { field: "exit_on_error", value: true }, description: "With Exit on Any Error: a vars expression on the answer, true to refuse the request (otherwise any status from 400 refuses it). It reads callout_status, callout_body, callout_http_<header>, a JSONPath of the JSON answer ($.decision) and the request's variables. Not with Exit on Status Codes." },
        { key: "ignore_timeouts", label: "Let Timeouts Through", type: "boolean", defaultValue: false, visibleWhen: { field: "exit_on_error", value: true }, description: "With Exit on Any Error: a connection or read timeout lets the request through (the call is logged as failed and let through); other failures still refuse it." },
      ],
    },
    {
      title: "Advanced",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "fire_and_forget", label: "Fire-and-Forget", type: "boolean", defaultValue: false, description: "Execute callout asynchronously without waiting for response." },
        { key: "max_body_size", label: "Max Body Size", type: "integer", defaultValue: 65536, suffix: "bytes", min: 1, max: 10485760, description: "Bytes of the request or response body that $request_body and $response_body send." },
        { key: "cache_ttl", label: "Cache TTL", type: "integer", defaultValue: 0, suffix: "s", min: 0, description: "Cache callout response for N seconds (0 = no cache)." },
        { key: "ssl_verify", label: "Verify SSL", type: "boolean", defaultValue: true },
        { key: "keepalive", label: "Connection Keepalive", type: "boolean", defaultValue: true },
      ],
    },
  ],
}

const DATA_MASKING: PluginFormDef = {
  pluginName: "data-masking",
  groups: [
    {
      title: "Masking Rules",
      description: "Define fields to mask in the JSON response body. Each rule specifies a JSONPath and masking strategy.",
      fields: [
        { key: "rules", label: "Rules (JSON)", type: "json", required: true, placeholder: "[\n  {\"path\": \"$.cpf\", \"strategy\": \"partial\", \"visible_chars\": 3},\n  {\"path\": \"$.data[*].email\", \"strategy\": \"email\"},\n  {\"path\": \"$.password\", \"strategy\": \"full\", \"replacement\": \"[REDACTED]\"}\n]", description: "JSON array of masking rules. Each rule needs a 'path' (JSONPath: $.a.b, $.list[*].c, or $[*].c for a top-level array) and 'strategy' (full, partial, hash, email, phone). Optional: 'replacement' for full strategy, 'visible_chars' for partial strategy." },
      ],
    },
    {
      title: "Options",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "content_types", label: "Content Types (JSON array)", type: "json", placeholder: "[\"application/json\"]", description: "Response content-types to process. Defaults to application/json." },
        { key: "enabled_for_debug", label: "Debug Bypass", type: "boolean", defaultValue: false, description: "Skip masking when X-FuseOne-Debug header is present." },
        { key: "max_body_size", label: "Max document size", type: "integer", defaultValue: 67108864, min: 1, max: 67108864, suffix: "bytes", description: "Largest response masked, as received and after decompression. A larger declared length is answered with 502; a larger body found later reaches the client empty, never unmasked." },
      ],
    },
  ],
}

const XML_JSON: PluginFormDef = {
  pluginName: "xml-json",
  groups: [
    {
      title: "XML to JSON",
      description: "XML answers (text/xml, application/xml, application/soap+xml) reach the client as JSON. Values stay text.",
      fields: [
        { key: "unwrap_envelope", label: "Unwrap the SOAP envelope", type: "boolean", defaultValue: false, description: "Answer with the content of the envelope's Body only." },
        { key: "strip_namespaces", label: "Strip namespaces", type: "boolean", defaultValue: true, description: "soap:Body becomes Body; xmlns attributes are dropped." },
        { key: "fault_status", label: "Fault status", type: "integer", defaultValue: 502, min: 200, max: 599, description: "Status of an XML answer the upstream sent with 500 (a SOAP fault)." },
        { key: "max_body_size", label: "Max answer size", type: "integer", defaultValue: 8388608, min: 1, max: 67108864, suffix: "bytes", description: "Larger answers (after decompression) are not converted: the client gets an empty body." },
      ],
    },
  ],
}

const THREAT_PROTECTION: PluginFormDef = {
  pluginName: "threat-protection",
  groups: [
    {
      title: "JSON Structure Limits",
      description: "Limit JSON payload structure to prevent resource exhaustion attacks.",
      fields: [
        { key: "json.max_depth", label: "Max Depth", type: "integer", defaultValue: 20, min: 1, max: 100, description: "Maximum nesting depth for JSON objects/arrays." },
        { key: "json.max_array_length", label: "Max Array Length", type: "integer", defaultValue: 1000, min: 1, description: "Maximum number of elements in any JSON array." },
        { key: "json.max_object_entries", label: "Max Object Entries", type: "integer", defaultValue: 500, min: 1, description: "Maximum number of key-value pairs in any JSON object." },
        { key: "json.max_string_length", label: "Max String Length", type: "integer", defaultValue: 100000, min: 1, description: "Maximum length of any string value in the JSON body." },
        { key: "json.max_body_size", label: "Max Body Size", type: "integer", defaultValue: 1048576, min: 1, suffix: "bytes", description: "Maximum request body size in bytes (default 1 MB)." },
      ],
    },
    {
      title: "Injection Detection",
      description: "Detect common injection attacks in request parameters.",
      fields: [
        { key: "injection.sql_injection", label: "SQL Injection", type: "boolean", defaultValue: true, description: "Detect SQL injection patterns." },
        { key: "injection.xss", label: "XSS Detection", type: "boolean", defaultValue: true, description: "Detect cross-site scripting patterns." },
        { key: "injection.scan_headers", label: "Scan Headers", type: "boolean", defaultValue: false, description: "Check request headers for injection patterns." },
        { key: "injection.scan_query", label: "Scan Query Params", type: "boolean", defaultValue: true, description: "Check URL query parameters for injection patterns." },
        { key: "injection.scan_body", label: "Scan Body", type: "boolean", defaultValue: true, description: "Check request body for injection patterns." },
      ],
    },
    {
      title: "Action",
      fields: [
        { key: "action", label: "On Threat Detected", type: "enum", defaultValue: "reject", options: [
          { value: "reject", label: "Reject (403 Forbidden)" },
          { value: "log", label: "Log Only (allow request)" },
        ], description: "Action to take when a threat is detected." },
      ],
    },
  ],
}

// --- Registry ---


// --- FuseOne Gateway only ---

const SCRIPT: PluginFormDef = {
  pluginName: "script",
  groups: [
    {
      title: "Script",
      description: "Declare the phases you need as functions: request(r), response(r), body(r, text), log(r).",
      fields: [
        { key: "source", label: "Source (JavaScript)", type: "text", required: true, placeholder: "function request(r) {\n  r.setHeader(\"x-route\", r.routeId)\n}" },
        { key: "on_error", label: "On Error", type: "enum", defaultValue: "fail", description: "fail answers 500 when the script throws, times out or runs out of memory; continue goes on as if it had not run", options: [
          { value: "fail", label: "Fail (500)" },
          { value: "continue", label: "Continue" },
        ]},
      ],
    },
    {
      title: "Limits",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "timeout_ms", label: "Timeout", type: "integer", defaultValue: 10, min: 1, max: 1000, suffix: "ms", description: "Time of one call" },
        { key: "memory_limit_mb", label: "Memory", type: "integer", defaultValue: 16, min: 1, max: 256, suffix: "MiB" },
        { key: "max_body_size", label: "Max Body Size", type: "integer", defaultValue: 1048576, min: 1, max: 10485760, suffix: "bytes", description: "Bytes of the answer the body phase holds" },
        { key: "read_request_body", label: "Read Request Body", type: "boolean", defaultValue: false, description: "r.body in the request phase" },
      ],
    },
  ],
}

const CLIENT_CERT: PluginFormDef = {
  pluginName: "client-cert",
  displayConfig(config) {
    const r = config.revocation
    if (!r || typeof r !== "object" || Array.isArray(r)) return config
    return { ...config, revocation: { mode: "crl", ...r } }
  },
  afterEdit(next, key) {
    if (key === "revocation.mode") {
      const r = next.revocation as FormConfig | undefined
      if (!r?.mode) delete next.revocation
    }
    return next
  },
  groups: [
    {
      title: "Certificate",
      fields: [
        { key: "source", label: "Source", type: "enum", defaultValue: "tls", description: "Where the certificate comes from", options: [
          { value: "tls", label: "TLS handshake (mTLS on the certificate)" },
          { value: "header", label: "Header of a proxy in front" },
          { value: "body", label: "JSON body field" },
        ]},
        { key: "header", label: "Header", type: "string", placeholder: "ssl-client-cert", description: "ingress-nginx: ssl-client-cert; Cloudflare: cf-client-cert-der-base64; Envoy: x-forwarded-client-cert", visibleWhen: { field: "source", value: "header" } },
        { key: "trusted_addresses", label: "Trusted Proxies", type: "string-array", placeholder: "10.0.0.0/8", description: "Only these peers' header is believed: set it", visibleWhen: { field: "source", value: "header" } },
        { key: "body_field", label: "Body Field", type: "string", placeholder: "certificate", visibleWhen: { field: "source", value: "body" } },
        { key: "ca", label: "Certificate Authorities (PEM)", type: "text", description: "Required for a header or body; with TLS, the certificate entry's check is relied on when empty" },
        { key: "required", label: "Required", type: "boolean", defaultValue: true, description: "Off: requests without a certificate go on, those with one are checked" },
        { key: "check_validity", label: "Check Validity Dates", type: "boolean", defaultValue: true },
      ],
    },
    {
      title: "Names",
      collapsible: true,
      defaultOpen: false,
      description: "To match the CN with a variable or a body field, set cn_match in the JSON editor: {\"var\": \"consumer_name\"}.",
      fields: [
        { key: "allowed_cn", label: "Allowed CNs", type: "string-array" },
        { key: "blocked_cn", label: "Blocked CNs", type: "string-array" },
        { key: "cn_first_label", label: "Compare First Label Only", type: "boolean", defaultValue: false, description: "acme of acme.devices.example" },
      ],
    },
    {
      title: "Revocation",
      collapsible: true,
      defaultOpen: false,
      description: "Selecting Off removes the revocation settings. Settings without a mode use CRL.",
      fields: [
        { key: "revocation.mode", label: "Mode", type: "enum", options: [
          { value: "", label: "Off" },
          { value: "crl", label: "CRL" },
          { value: "ocsp", label: "OCSP" },
        ]},
        { key: "revocation.endpoints", label: "Endpoints", type: "string-array", placeholder: "https://pki.example.com/ca.crl", description: "Tried before the certificate's own" },
        { key: "revocation.allowed_hosts", label: "Allowed Hosts", type: "string-array", placeholder: "pki.example.com", description: "Bounds what may be called" },
        { key: "revocation.on_unavailable", label: "When Unavailable", type: "enum", options: [
          { value: "fail", label: "Refuse" },
          { value: "pass", label: "Let through" },
        ]},
        { key: "revocation.cache_ttl", label: "Cache TTL", type: "integer", min: 0, suffix: "s", placeholder: "3600" },
        { key: "revocation.timeout_ms", label: "Timeout", type: "integer", min: 1, suffix: "ms", placeholder: "5000" },
      ],
    },
    {
      title: "Token Binding & Response",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "token_binding.header", label: "Bound Token Header", type: "string", placeholder: "authorization", description: "The token must carry the certificate's thumbprint (RFC 8705 cnf.x5t#S256); empty: not checked" },
        { key: "rejected_code", label: "Rejected Status", type: "integer", defaultValue: 401, min: 400, max: 599 },
        { key: "rejected_msg", label: "Rejected Message", type: "string", defaultValue: "Client certificate refused" },
      ],
    },
  ],
}

const HMAC_SIGNATURE: PluginFormDef = {
  pluginName: "hmac-signature",
  displayConfig: (config) => ({ ...config, scheme: config.scheme ?? "plain" }),
  afterEdit(next, key) {
    if (key === "scheme" && next.scheme !== "plain") {
      delete next.algorithm
      delete next.encoding
      delete next.prefix
    }
    return next
  },
  groups: [
    {
      title: "Signature",
      fields: [
        { key: "scheme", label: "Sender", type: "enum", defaultValue: "plain", options: [
          { value: "plain", label: "Custom (plain HMAC of the body)" },
          { value: "github", label: "GitHub" },
          { value: "stripe", label: "Stripe" },
          { value: "slack", label: "Slack" },
          { value: "shopify", label: "Shopify" },
        ]},
        { key: "secret", label: "Secret", type: "password", description: "Or a $secret:// or $env:// reference" },
        { key: "secrets", label: "Secrets (rotation)", type: "string-array", description: "Several secrets while one is rotated: any of them signs" },
        { key: "header", label: "Header", type: "string", placeholder: "the sender's", description: "Defaults to the sender's header" },
        { key: "algorithm", label: "Algorithm", type: "enum", defaultValue: "sha256", visibleWhen: { field: "scheme", value: "plain" }, options: [
          { value: "sha1", label: "SHA-1" },
          { value: "sha256", label: "SHA-256" },
          { value: "sha384", label: "SHA-384" },
          { value: "sha512", label: "SHA-512" },
        ]},
        { key: "encoding", label: "Encoding", type: "enum", defaultValue: "hex", visibleWhen: { field: "scheme", value: "plain" }, options: [
          { value: "hex", label: "Hex" },
          { value: "base64", label: "Base64" },
          { value: "base64url", label: "Base64url" },
        ]},
        { key: "prefix", label: "Prefix", type: "string", placeholder: "sha256=", visibleWhen: { field: "scheme", value: "plain" } },
      ],
    },
    {
      title: "Limits & Response",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "tolerance", label: "Timestamp Tolerance", type: "integer", defaultValue: 300, min: 0, suffix: "s", description: "Stripe and Slack; 0: not checked" },
        { key: "max_body_size", label: "Max Body Size", type: "integer", defaultValue: 1048576, min: 1, suffix: "bytes" },
        { key: "rejected_code", label: "Rejected Status", type: "integer", defaultValue: 401, min: 400, max: 599 },
        { key: "rejected_msg", label: "Rejected Message", type: "string", defaultValue: "Invalid signature" },
      ],
    },
  ],
}

const CLIENT_IP_ALLOWLIST: PluginFormDef = {
  pluginName: "client-ip-allowlist",
  afterEdit(next, key) {
    if (key === "client_id_source") {
      if (next.client_id_source !== "var") delete next.client_id_var
      if (next.client_id_source !== "token_request") delete next.max_body_size
    }
    return next
  },
  groups: [
    {
      title: "Clients",
      fields: [
        { key: "client_id_source", label: "Client From", type: "enum", defaultValue: "oauth", options: [
          { value: "oauth", label: "OIDC JWT token (the validated token's client)" },
          { value: "consumer", label: "Application (consumer)" },
          { value: "var", label: "Variable" },
          { value: "token_request", label: "Token request (/token route)" },
        ]},
        { key: "client_id_var", label: "Variable", type: "string", placeholder: "http_x_client_id", visibleWhen: { field: "client_id_source", value: "var" } },
        { key: "rules", label: "Rules", type: "json", required: true, description: "[{\"client_id\": \"app-a\", \"ips\": \"10.0.0.1, 200.10.0.0/24\"}]: IPs and CIDRs per client" },
        { key: "unknown_client_action", label: "Unknown Clients", type: "enum", defaultValue: "deny", options: [
          { value: "deny", label: "Deny" },
          { value: "allow", label: "Allow (rules bind only the registered)" },
        ]},
      ],
    },
    {
      title: "Response",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "rejected_code", label: "Rejected Status", type: "integer", defaultValue: 403, min: 400, max: 599 },
        { key: "max_body_size", label: "Max Body Size", type: "integer", defaultValue: 16384, min: 1, max: 1048576, suffix: "bytes", visibleWhen: { field: "client_id_source", value: "token_request" } },
      ],
    },
  ],
}

const GEOIP_RESTRICTION: PluginFormDef = {
  pluginName: "geoip-restriction",
  groups: [
    {
      title: "Rules",
      description: "A rule is {\"country\": \"BR\"}, {\"continent\": \"EU\"} or {\"latitude\": -23.55, \"longitude\": -46.63, \"distance\": 50000} (meters). Deny wins; with allow rules, clients in none are refused.",
      fields: [
        { key: "allow", label: "Allow", type: "json", placeholder: "[{\"country\": \"BR\"}]" },
        { key: "deny", label: "Deny", type: "json", placeholder: "[{\"country\": \"PT\"}]" },
        { key: "fail_on_unknown", label: "Refuse Unknown Addresses", type: "boolean", defaultValue: true, description: "Addresses the GeoIP database does not know, private ones among them" },
      ],
    },
    {
      title: "Response",
      collapsible: true,
      defaultOpen: false,
      fields: [
        { key: "rejected_code", label: "Rejected Status", type: "integer", defaultValue: 403, min: 400, max: 599 },
        { key: "rejected_msg", label: "Rejected Message", type: "string", defaultValue: "You're not allowed to access this resource" },
      ],
    },
  ],
}

export const PLUGIN_FORM_REGISTRY: Record<string, PluginFormDef> = {
  // Authentication
  "key-auth": KEY_AUTH,
  "basic-auth": BASIC_AUTH,
  "jwt-auth": JWT_AUTH,
  "hmac-auth": HMAC_AUTH,
  "openid-connect": OPENID_CONNECT,
  "forward-auth": FORWARD_AUTH,
  "authz-keycloak": AUTHZ_KEYCLOAK,
  "wolf-rbac": WOLF_RBAC,
  "ldap-auth": LDAP_AUTH,
  "authz-casbin": AUTHZ_CASBIN,
  "authz-casdoor": AUTHZ_CASDOOR,
  "cas-auth": CAS_AUTH,
  "opa": OPA,
  "oidc-jwt": OIDC_JWT,
  // Security
  "ip-restriction": IP_RESTRICTION,
  "uri-blocker": URI_BLOCKER,
  "cors": CORS,
  "csrf": CSRF,
  "consumer-restriction": CONSUMER_RESTRICTION,
  "request-validation": REQUEST_VALIDATION,
  "ua-restriction": UA_RESTRICTION,
  "referer-restriction": REFERER_RESTRICTION,
  // Traffic Control
  "limit-req": LIMIT_REQ,
  "limit-conn": LIMIT_CONN,
  "limit-count": LIMIT_COUNT,
  "traffic-split": TRAFFIC_SPLIT,
  "request-id": REQUEST_ID,
  "proxy-cache": PROXY_CACHE,
  "graphql-proxy-cache": GRAPHQL_PROXY_CACHE,
  "public-api": PUBLIC_API,
  "api-breaker": API_BREAKER,
  "proxy-mirror": PROXY_MIRROR,
  "client-control": CLIENT_CONTROL,
  "real-ip": REAL_IP,
  "workflow": WORKFLOW,
  // Transformation
  "proxy-rewrite": PROXY_REWRITE,
  "response-rewrite": RESPONSE_REWRITE,
  "grpc-transcode": GRPC_TRANSCODE,
  "fault-injection": FAULT_INJECTION,
  "redirect": REDIRECT,
  "body-transformer": BODY_TRANSFORMER,
  "mocking": MOCKING,
  "serverless-pre-function": SERVERLESS_PRE_FUNCTION,
  "serverless-post-function": SERVERLESS_POST_FUNCTION,
  "gzip": GZIP,
  "grpc-web": GRPC_WEB,
  "openwhisk": OPENWHISK,
  // Observability
  "prometheus": PROMETHEUS,
  "http-logger": HTTP_LOGGER,
  "kafka-logger": KAFKA_LOGGER,
  "elasticsearch-logger": ELASTICSEARCH_LOGGER,
  "clickhouse-logger": CLICKHOUSE_LOGGER,
  "syslog": SYSLOG,
  "zipkin": ZIPKIN,
  "opentelemetry": OPENTELEMETRY,
  "skywalking": SKYWALKING,
  "datadog": DATADOG,
  "skywalking-logger": SKYWALKING_LOGGER,
  "tcp-logger": TCP_LOGGER,
  "udp-logger": UDP_LOGGER,
  "rocketmq-logger": ROCKETMQ_LOGGER,
  "google-cloud-logging": GOOGLE_CLOUD_LOGGING,
  "splunk-hec-logging": SPLUNK_HEC_LOGGING,
  "loggly": LOGGLY,
  "sls-logger": SLS_LOGGER,
  "tencent-cloud-cls": TENCENT_CLOUD_CLS,
  "file-logger": FILE_LOGGER,
  // Serverless
  "aws-lambda": AWS_LAMBDA,
  "azure-functions": AZURE_FUNCTIONS,
  // AI Gateway
  "ai-proxy": AI_PROXY,
  "ai-proxy-multi": AI_PROXY_MULTI,
  "ai-prompt-guard": AI_PROMPT_GUARD,
  "ai-prompt-decorator": AI_PROMPT_DECORATOR,
  "ai-prompt-template": AI_PROMPT_TEMPLATE,
  "ai-request-rewrite": AI_REQUEST_REWRITE,
  "ai-rate-limiting": AI_RATE_LIMITING,
  "ai-rag": AI_RAG,
  "ai-cache": AI_CACHE,
  "ai-aws-content-moderation": AI_AWS_CONTENT_MODERATION,
  "ai-aliyun-content-moderation": AI_ALIYUN_CONTENT_MODERATION,
  "ai-lakera-guard": AI_LAKERA_GUARD,
  // FuseOne Custom Plugins
  "http-callout": HTTP_CALLOUT,
  "data-masking": DATA_MASKING,
  "xml-json": XML_JSON,
  "threat-protection": THREAT_PROTECTION,
  // FuseOne Gateway only
  script: SCRIPT,
  "client-cert": CLIENT_CERT,
  "hmac-signature": HMAC_SIGNATURE,
  "client-ip-allowlist": CLIENT_IP_ALLOWLIST,
  "geoip-restriction": GEOIP_RESTRICTION,
}

// --- Application (consumer) credentials ---

/** Credential forms of auth plugins whose consumer side differs from the route's. */
const CREDENTIAL_FORMS: Record<string, PluginFormDef> = {
  "oidc-jwt": {
    pluginName: "oidc-jwt",
    groups: [{
      title: "Client",
      fields: [
        { key: "client_id", label: "Client ID", type: "string", required: true, placeholder: "orders-app", description: "The client the provider issues the tokens to (azp, cid or appid)" },
      ],
    }],
  },
  "ldap-auth": {
    pluginName: "ldap-auth",
    groups: [{
      title: "Directory User",
      fields: [
        { key: "user_dn", label: "User DN", type: "string", required: true, placeholder: "cn=ann,ou=users,dc=example,dc=org", description: "The DN the user binds as: uid attribute, username, base DN" },
      ],
    }],
  },
}

/** The form of an application's credential for an auth plugin. */
export function credentialForm(plugin: string): PluginFormDef | undefined {
  return CREDENTIAL_FORMS[plugin] ?? PLUGIN_FORM_REGISTRY[plugin]
}
