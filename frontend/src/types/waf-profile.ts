// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** A WAF profile: how the gateway's web application firewall (the OWASP
 * Core Rule Set) inspects the routes and services it names. Platform flows
 * bind one with a `waf` policy, `{"profile": "<id>"}`. */
export interface WafProfile {
  id: string
  name?: string
  desc?: string
  /** `detect` (default) logs and lets the request through; `block` answers 403. */
  mode?: "detect" | "block"
  /** 1 (default) to 4. */
  paranoia_level?: number
  /** Core Rule Set groups left out, by number. */
  exclude?: number[]
  /** Rule ids or ranges left out. */
  remove_rules?: string[]
  /** Inspect responses too, for detection only. */
  response?: boolean
  /** Bytes; 1 MiB by default. */
  body_limit?: number
  /** SecLang run after the rule set: exceptions, custom rules. */
  directives?: string
  /** Route ids. */
  routes?: string[]
  /** Service ids. */
  services?: string[]
}

export interface WafProfileList {
  list: WafProfile[]
  total: number
}

/** A route or service a profile can name. */
export interface WafTarget {
  id: string
  label: string
  detail: string
  /** A profile names it, but it is no longer there (deleted). */
  missing?: boolean
}
