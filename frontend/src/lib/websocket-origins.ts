// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The WebSocket allowed origins field: one origin per line (commas work
// too). The API normalizes and validates each one.
export function parseOrigins(text: string): string[] {
  return text
    .split(/[\n,]/)
    .map((o) => o.trim())
    .filter((o) => o !== "")
}

export function formatOrigins(origins: string[] | undefined): string {
  return (origins ?? []).join("\n")
}
