// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** The plugins a stream route takes, and the configuration each starts with. */
export const STREAM_PLUGINS = [
  {
    name: "ip-restriction",
    label: "IP Restriction",
    description: "Whitelist or blacklist client IPs",
  },
  {
    name: "limit-conn",
    label: "Connection Limit",
    description: "Limit concurrent connections",
  },
  {
    name: "mqtt-proxy",
    label: "MQTT Proxy",
    description: "Dynamic routing based on MQTT client_id",
  },
  {
    name: "traffic-split",
    label: "Traffic Split",
    description: "Send a weighted share of the connections to other upstreams",
  },
  {
    name: "syslog",
    label: "Syslog",
    description: "Log each connection to a syslog server",
  },
] as const

export function defaultStreamPluginConfig(
  pluginName: string
): Record<string, unknown> {
  switch (pluginName) {
    case "ip-restriction":
      return { whitelist: ["127.0.0.1", "10.0.0.0/8"] }
    case "limit-conn":
      return {
        conn: 100,
        burst: 50,
        default_conn_delay: 0.1,
        key_type: "var",
        key: "remote_addr",
      }
    case "mqtt-proxy":
      return { protocol_name: "MQTT", protocol_level: 4 }
    case "traffic-split":
      return {
        rules: [
          {
            weighted_upstreams: [
              {
                upstream: { type: "roundrobin", nodes: { "127.0.0.1:5433": 1 } },
                weight: 1,
              },
              { weight: 1 },
            ],
          },
        ],
      }
    case "syslog":
      // stream connections are logged only with a log_format
      return {
        host: "127.0.0.1",
        port: 514,
        sock_type: "udp",
        flush_limit: 1,
        log_format: {
          client: "$remote_addr",
          status: "$status",
          protocol: "$protocol",
          upstream: "$upstream_addr",
          bytes_sent: "$bytes_sent",
          bytes_received: "$bytes_received",
          session_time: "$session_time",
        },
      }
    default:
      return {}
  }
}
