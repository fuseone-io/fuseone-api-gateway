// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import {
  CRS_GROUPS,
  emptyWafForm,
  formFromProfile,
  profileFromForm,
  bindingConflict,
  pickerTargets,
  targetOwners,
} from "@/lib/waf-profiles"
import type { WafProfile } from "@/types/waf-profile"

vi.mock("@/lib/api-client", () => ({
  api: {
    listWafProfiles: vi.fn(),
    saveWafProfile: vi.fn(),
    createWafProfile: vi.fn(),
    deleteWafProfile: vi.fn(),
    listResource: vi.fn(),
  },
}))

import { api } from "@/lib/api-client"
import { useWafProfileStore } from "@/stores/waf-profile-store"

describe("profileFromForm", () => {
  it("builds a profile from the form fields", () => {
    const form = {
      ...emptyWafForm(),
      id: "public",
      name: "Public APIs",
      mode: "block" as const,
      paranoiaLevel: "2",
      exclude: [944, 933],
      removeRules: "920350\n942100-942199",
      response: true,
      bodyLimitKiB: "64",
      directives: 'SecRuleUpdateTargetById 942100 "!ARGS:query"',
      routes: ["orders"],
      services: ["shop"],
    }
    expect(profileFromForm(form)).toEqual({
      ok: true,
      profile: {
        id: "public",
        name: "Public APIs",
        mode: "block",
        paranoia_level: 2,
        exclude: [933, 944],
        remove_rules: ["920350", "942100-942199"],
        response: true,
        body_limit: 65536,
        directives: 'SecRuleUpdateTargetById 942100 "!ARGS:query"',
        routes: ["orders"],
        services: ["shop"],
      },
    })
  })

  it("leaves out what the form leaves empty", () => {
    expect(profileFromForm({ ...emptyWafForm(), id: "watch" })).toEqual({
      ok: true,
      profile: { id: "watch", mode: "detect", paranoia_level: 1, response: false, routes: [], services: [] },
    })
  })

  it("names the first invalid field", () => {
    const base = { ...emptyWafForm(), id: "p" }
    expect(profileFromForm({ ...base, id: "has space" })).toEqual({ ok: false, field: "id" })
    expect(profileFromForm({ ...base, removeRules: "1001; SecRuleEngine Off" })).toEqual({
      ok: false,
      field: "removeRules",
    })
    expect(profileFromForm({ ...base, bodyLimitKiB: "0" })).toEqual({ ok: false, field: "bodyLimit" })
    expect(profileFromForm({ ...base, bodyLimitKiB: String(64 * 1024 + 1) })).toEqual({
      ok: false,
      field: "bodyLimit",
    })
    expect(profileFromForm({ ...base, directives: "  include /etc/passwd" })).toEqual({
      ok: false,
      field: "directives",
    })
  })

  it("refuses a rule removed twice and a limit below one byte", () => {
    const base = { ...emptyWafForm(), id: "p" }
    expect(profileFromForm({ ...base, removeRules: "920350\n920350" })).toEqual({
      ok: false,
      field: "removeRules",
    })
    expect(profileFromForm({ ...base, removeRules: "920350, 920350" })).toEqual({
      ok: false,
      field: "removeRules",
    })
    expect(profileFromForm({ ...base, bodyLimitKiB: "0.0001" })).toEqual({ ok: false, field: "bodyLimit" })
    // one byte, and the most there is
    const one = profileFromForm({ ...base, bodyLimitKiB: String(1 / 1024) })
    expect(one.ok && one.profile.body_limit).toBe(1)
    const most = profileFromForm({ ...base, bodyLimitKiB: String(64 * 1024) })
    expect(most.ok && most.profile.body_limit).toBe(64 * 1024 * 1024)
    // 1025 bytes come back as they were
    const odd = profileFromForm({ ...base, bodyLimitKiB: String(1025 / 1024) })
    expect(odd.ok && odd.profile.body_limit).toBe(1025)
  })

  it("round-trips a stored profile", () => {
    const p: WafProfile = {
      id: "p",
      mode: "block",
      paranoia_level: 3,
      exclude: [933],
      remove_rules: ["1"],
      response: false,
      body_limit: 2048,
      routes: ["r"],
      services: [],
    }
    expect(profileFromForm(formFromProfile(p))).toEqual({ ok: true, profile: p })
  })
})

describe("CRS_GROUPS", () => {
  it("lists only the groups the gateway lets a profile leave out", () => {
    const allowed = [911, 913, 920, 921, 922, 930, 931, 932, 933, 934, 941, 942, 943, 944, 950, 951, 952, 953, 954, 955, 956]
    expect(CRS_GROUPS.map((g) => g.id).sort()).toEqual(allowed)
    // the ones that depend on the backend's stack are marked
    expect(CRS_GROUPS.filter((g) => g.stack).map((g) => g.id)).toEqual([933, 944, 952, 953, 954])
  })
})

describe("bindingConflict", () => {
  const profiles: WafProfile[] = [
    { id: "a", routes: ["r1"], services: ["s1"] },
    { id: "b", routes: ["r2"] },
  ]
  it("finds a route or service another profile names", () => {
    expect(bindingConflict(profiles, "c", ["r9", "r2"], [])).toEqual({ kind: "route", id: "r2", profile: "b" })
    expect(bindingConflict(profiles, "c", [], ["s1"])).toEqual({ kind: "service", id: "s1", profile: "a" })
  })
  it("lets a profile keep its own", () => {
    expect(bindingConflict(profiles, "a", ["r1"], ["s1"])).toBeNull()
  })
})

describe("pickerTargets", () => {
  const catalog = [
    { id: "r1", label: "Orders", detail: "/orders" },
    { id: "r2", label: "Payments", detail: "/payments" },
  ]
  it("lists the catalog, then the ids chosen that are gone from it", () => {
    expect(pickerTargets(catalog, ["r2", "gone"])).toEqual([
      ...catalog,
      { id: "gone", label: "gone", detail: "", missing: true },
    ])
  })
  it("adds nothing when every choice is there", () => {
    expect(pickerTargets(catalog, ["r1"])).toEqual(catalog)
  })
})

describe("targetOwners", () => {
  it("finds who names each target, leaving out the profile edited", () => {
    const profiles: WafProfile[] = [
      { id: "a", routes: ["r1"] },
      { id: "b", routes: ["r2"] },
    ]
    const owners = targetOwners(profiles, "routes", "a")
    expect(owners.get("r2")).toBe("b")
    expect(owners.has("r1")).toBe(false)
  })
})

describe("useWafProfileStore", () => {
  beforeEach(() => {
    vi.clearAllMocks()
    useWafProfileStore.setState({ profiles: [], routes: [], services: [], loading: false })
  })

  it("loads the profiles with the routes and services they can name", async () => {
    vi.mocked(api.listWafProfiles).mockResolvedValue({ list: [{ id: "a" }], total: 1 })
    vi.mocked(api.listResource).mockImplementation(async (r: string) => ({
      list:
        r === "routes"
          ? [{ key: "/apisix/routes/r1", value: { id: "r1", name: "Orders", uri: "/orders/*" } }]
          : [{ key: "/apisix/services/s1", value: { id: "s1", name: "Shop" } }],
      total: 1,
    }))
    await useWafProfileStore.getState().fetchAll()
    const s = useWafProfileStore.getState()
    expect(s.profiles).toEqual([{ id: "a" }])
    expect(s.routes).toEqual([{ id: "r1", label: "Orders", detail: "/orders/*" }])
    expect(s.services).toEqual([{ id: "s1", label: "Shop", detail: "" }])
  })

  it("keeps saves and deletions in step", async () => {
    vi.mocked(api.saveWafProfile).mockImplementation(async (p) => p)
    vi.mocked(api.createWafProfile).mockImplementation(async (p) => p)
    vi.mocked(api.deleteWafProfile).mockResolvedValue(undefined)
    const st = useWafProfileStore.getState()
    await st.createProfile({ id: "a" })
    await st.saveProfile({ id: "a", mode: "block" })
    await st.createProfile({ id: "b" })
    await st.deleteProfile("b")
    expect(useWafProfileStore.getState().profiles).toEqual([{ id: "a", mode: "block" }])
  })
})
