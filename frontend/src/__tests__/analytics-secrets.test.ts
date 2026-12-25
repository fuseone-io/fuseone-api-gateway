// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect } from "vitest"
import { savedSecrets } from "@/lib/analytics-secrets"

describe("analytics backend credentials", () => {
  it("tells which are saved, never their values", () => {
    expect(
      savedSecrets({
        trace_backend: { clickhouse: { addr: "c", password_set: true }, elasticsearch: { api_key_set: true, password_set: false } },
        metrics_backend: { prometheus: { url: "p", password_set: true } },
      }),
    ).toEqual({ clickhouse: true, elasticsearch: false, elasticsearchKey: true, prometheus: true })
  })

  it("is none saved without settings", () => {
    expect(savedSecrets(null)).toEqual({ clickhouse: false, elasticsearch: false, elasticsearchKey: false, prometheus: false })
  })
})
