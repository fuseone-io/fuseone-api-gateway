// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** What a list holds: IP addresses and CIDR ranges, ISO 3166 country
 * codes, or plain strings. */
export type ListKind = "ip" | "country" | "string"

export interface ListItem {
  value: string
  comment?: string
}

/** A named list. Policies name it with `$list://<id>` where they take a
 * list of values (an IP allowlist, countries, user agents): the gateway
 * puts the list's values in its place. */
export interface NamedList {
  id: string
  name?: string
  desc?: string
  kind: ListKind
  items: ListItem[]
}

export interface NamedListList {
  list: NamedList[]
  total: number
}
