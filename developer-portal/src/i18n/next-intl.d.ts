// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { Locale } from "./config"
import type { Messages } from "./messages"

// Message keys and locales are checked when the portal compiles.
declare module "next-intl" {
  interface AppConfig {
    Locale: Locale
    Messages: Messages
  }
}
