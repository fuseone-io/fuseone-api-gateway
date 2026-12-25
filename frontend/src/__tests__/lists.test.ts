// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs"
import { resolve } from "node:path"
import { describe, it, expect, beforeEach, vi } from "vitest"
import {
  formatEntries,
  listFromForm,
  listReference,
  parseEntries,
  validEntry,
  emptyListForm,
  formFromList,
} from "@/lib/lists"
import type { ListKind, NamedList } from "@/types/list"

vi.mock("@/lib/api-client", () => ({
  api: {
    listLists: vi.fn(),
    saveList: vi.fn(),
    createList: vi.fn(),
    deleteList: vi.fn(),
  },
}))

import { api } from "@/lib/api-client"
import { useListStore } from "@/stores/list-store"

// The console accepts the entries the gateway can use, and no other.
describe("the gateway's list contract", () => {
  const contract = JSON.parse(
    readFileSync(resolve(__dirname, "../../../gateway/tests/contract/lists.json"), "utf8"),
  ) as Record<string, { kind: unknown; items: unknown }[]>
  const usable = (l: { kind: unknown; items: unknown }) =>
    ["ip", "country", "string"].includes(l.kind as string) &&
    Array.isArray(l.items) &&
    l.items.every(
      (i: { value: unknown }) => typeof i.value === "string" && validEntry(l.kind as ListKind, i.value.trim()),
    )
  it.each(contract.accepted)("accepts %j", (l) => expect(usable(l)).toBe(true))
  it.each(contract.unusable)("refuses %j", (l) => expect(usable(l)).toBe(false))
})

describe("validEntry", () => {
  it("reads addresses and ranges as the gateway does", () => {
    for (const v of ["10.0.0.1", "10.0.0.0/8", "0.0.0.0/0", "2001:db8::/32", "::1", "::ffff:10.0.0.1", "::/0"])
      expect(validEntry("ip", v), v).toBe(true)
    for (const v of ["256.0.0.1", "10.0.0", "1.2.3.4/33", "::1/129", "2001:db8::/", "1:2:3:4:5:6:7:8:9", "a b", "[::1]", "10.0.0.1/08"])
      expect(validEntry("ip", v), v).toBe(false)
  })
  it("keeps strings to 512 bytes", () => {
    expect(validEntry("string", "x".repeat(512))).toBe(true)
    expect(validEntry("string", "ç".repeat(257))).toBe(false)
  })
})

describe("entries as text", () => {
  it("reads one entry a line, with a comment after ' #'", () => {
    expect(parseEntries("# offices\n10.1.0.0/16  # Recife\n\n 192.0.2.7 \nBad#Bot")).toEqual([
      { value: "10.1.0.0/16", comment: "Recife" },
      { value: "192.0.2.7" },
      { value: "Bad#Bot" },
    ])
  })
  it("writes them back the same way", () => {
    const items = [{ value: "10.1.0.0/16", comment: "Recife" }, { value: "192.0.2.7" }]
    expect(parseEntries(formatEntries(items))).toEqual(items)
  })
})

describe("listFromForm", () => {
  it("builds the list", () => {
    const form = { ...emptyListForm(), id: "offices", name: "Offices", entries: "10.0.0.1 # hq\n10.0.0.1" }
    expect(listFromForm(form)).toEqual({
      ok: true,
      list: { id: "offices", name: "Offices", kind: "ip", items: [{ value: "10.0.0.1", comment: "hq" }] },
    })
  })
  it("names the first bad line", () => {
    const form = { ...emptyListForm(), id: "c", kind: "country" as const, entries: "BR\n\nbra" }
    expect(listFromForm(form)).toEqual({ ok: false, field: "entries", line: 3, value: "bra" })
    expect(listFromForm({ ...emptyListForm(), id: "a b" })).toEqual({ ok: false, field: "id" })
  })
  it("round-trips a stored list", () => {
    const list: NamedList = { id: "bots", kind: "string", desc: "d", items: [{ value: "BadBot" }] }
    expect(listFromForm(formFromList(list))).toEqual({ ok: true, list })
  })
  it("refers to a list by id", () => expect(listReference("offices")).toBe("$list://offices"))
})

describe("useListStore", () => {
  beforeEach(() => useListStore.setState({ lists: [], loading: false }))
  it("keeps the saved and drops the deleted", async () => {
    vi.mocked(api.listLists).mockResolvedValue({ list: [{ id: "a", kind: "ip", items: [] }], total: 1 })
    await useListStore.getState().fetchAll()
    vi.mocked(api.saveList).mockImplementation(async (l) => l)
    await useListStore.getState().saveList({ id: "b", kind: "country", items: [{ value: "BR" }] })
    expect(useListStore.getState().lists.map((l) => l.id)).toEqual(["a", "b"])
    vi.mocked(api.deleteList).mockResolvedValue(undefined)
    await useListStore.getState().deleteList("a")
    expect(useListStore.getState().lists.map((l) => l.id)).toEqual(["b"])
  })
})

it("preserves string values and comments on a name-only edit", () => {
  const list: NamedList = {
    id: "words", kind: "string", items: [
      { value: "#tag" }, { value: "Bot #1" }, { value: "ok", comment: "line 1\nline 2" },
    ],
  }
  expect(listFromForm({ ...formFromList(list), name: "renamed" })).toEqual({
    ok: true, list: { ...list, name: "renamed" },
  })
})

it("an embedded IPv4 address must end its IPv6 address", () => {
  expect(validEntry("ip", "192.0.2.1::")).toBe(false)
})
