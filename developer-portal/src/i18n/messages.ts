// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { Locale } from "./config"
import en from "./messages/en.json"
import ptBR from "./messages/pt-BR.json"

export type Messages = typeof en

export const messages: Record<Locale, Messages> = {
  en,
  "pt-BR": ptBR,
}
