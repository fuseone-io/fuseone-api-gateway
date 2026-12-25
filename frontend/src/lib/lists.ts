// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { ListItem, ListKind, NamedList } from "@/types/list"

/** Starts a reference to a list, where a policy takes a list of values. */
export const LIST_PREFIX = "$list://"

export const LIST_KINDS: ListKind[] = ["ip", "country", "string"]

/** The most entries one list holds. */
export const MAX_ENTRIES = 100_000

/** The longest a string entry is, in bytes. */
const MAX_STRING = 512

export const listReference = (id: string) => `${LIST_PREFIX}${id}`

const LIST_ID = /^[A-Za-z0-9_.-]{1,64}$/

const decimal = (s: string, max: number) =>
  /^(0|[1-9][0-9]{0,2})$/.test(s) && Number(s) <= max

function ipv4(s: string): boolean {
  const parts = s.split(".")
  return parts.length === 4 && parts.every((p) => decimal(p, 255))
}

function ipv6(s: string): boolean {
  const halves = s.split("::")
  if (halves.length > 2) return false
  const groups = (h: string) => (h === "" ? [] : h.split(":"))
  const head = groups(halves[0])
  const tail = halves.length === 2 ? groups(halves[1]) : []
  const all = [...head, ...tail]
  let count = all.length
  // an IPv4 address may end it, as two groups
  const last = all[all.length - 1]
  if (last !== undefined && last.includes(".")) {
    if (!s.endsWith(last) || !ipv4(last)) return false
    all.pop()
    count += 1
  }
  if (!all.every((g) => /^[0-9A-Fa-f]{1,4}$/.test(g))) return false
  return halves.length === 2 ? count < 8 : count === 8
}

/** Whether the gateway can use the entry in a list of this kind
 * (gateway/tests/contract/lists.json). */
export function validEntry(kind: ListKind, value: string): boolean {
  switch (kind) {
    case "ip": {
      const [addr, len, ...rest] = value.split("/")
      if (rest.length) return false
      const v4 = ipv4(addr)
      if (!v4 && !ipv6(addr)) return false
      return len === undefined || decimal(len, v4 ? 32 : 128)
    }
    case "country":
      return /^[A-Z]{2}$/.test(value)
    case "string":
      return value !== "" && new TextEncoder().encode(value).length <= MAX_STRING
  }
}

/** Entries from text: one a line, a comment after " #"; blank lines and
 * lines starting with "#" are skipped. */
export function parseEntries(text: string): ListItem[] {
  const out: ListItem[] = []
  for (const line of text.split(/\r?\n/)) {
    const trimmed = line.trim()
    if (trimmed === "" || trimmed.startsWith("#")) continue
    // Only the editor's explicit, JSON-encoded entry uses this syntax.
    // Never unescape backslashes in ordinary values (often regexes).
    if (trimmed.startsWith("@item {")) {
      try {
        const item = JSON.parse(trimmed.slice(6)) as ListItem
        if (typeof item.value === "string" &&
            (item.comment === undefined || typeof item.comment === "string")) {
          out.push(item.comment ? { value: item.value, comment: item.comment } : { value: item.value })
          continue
        }
      } catch {
        // A plain string may also start with @item.
      }
    }
    const at = trimmed.search(/\s#/)
    const value = (at < 0 ? trimmed : trimmed.slice(0, at)).trim()
    const comment = at < 0 ? "" : trimmed.slice(at).replace(/^\s*#/, "").trim()
    out.push(comment ? { value, comment } : { value })
  }
  return out
}

/** The entries as text, as parseEntries reads them. */
export const formatEntries = (items: ListItem[]) =>
  items.map((i) => {
    if (/^#|^@item |\s#|[\r\n]/.test(i.value) ||
        (i.comment && (/[\r\n]/.test(i.comment) || i.comment.trim() !== i.comment))) {
      return `@item ${JSON.stringify(i)}`
    }
    return i.comment ? `${i.value} # ${i.comment}` : i.value
  }).join("\n")

export interface ListForm {
  id: string
  name: string
  desc: string
  kind: ListKind
  entries: string
  originalItems?: ListItem[]
}

export const emptyListForm = (): ListForm => ({ id: "", name: "", desc: "", kind: "ip", entries: "" })

export const formFromList = (l: NamedList): ListForm => ({
  id: l.id,
  name: l.name ?? "",
  desc: l.desc ?? "",
  kind: l.kind,
  entries: formatEntries(l.items),
  originalItems: l.items,
})

export type ListFormResult =
  | { ok: true; list: NamedList }
  | { ok: false; field: "id" }
  | { ok: false; field: "entries"; line?: number; value?: string }

/** The list the form describes, each value once, or the first bad field. */
export function listFromForm(form: ListForm): ListFormResult {
  const id = form.id.trim()
  if (!LIST_ID.test(id)) return { ok: false, field: "id" }
  const items: ListItem[] = []
  const seen = new Set<string>()
  const lines = form.entries.split(/\r?\n/)
  for (let i = 0; i < lines.length; i++) {
    const [item] = parseEntries(lines[i])
    if (!item) continue
    if (!validEntry(form.kind, item.value)) return { ok: false, field: "entries", line: i + 1, value: item.value }
    if (seen.has(item.value)) continue
    seen.add(item.value)
    items.push(item)
  }
  if (items.length > MAX_ENTRIES) return { ok: false, field: "entries" }
  // Preserve duplicate values and their distinct comments on metadata edits.
  const unchanged = form.originalItems && form.entries === formatEntries(form.originalItems)
  const list: NamedList = { id, kind: form.kind, items: unchanged ? form.originalItems! : items }
  if (form.name.trim()) list.name = form.name.trim()
  if (form.desc.trim()) list.desc = form.desc.trim()
  return { ok: true, list }
}
