// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Plugins that refuse requests: CORS, CSRF, allow/deny lists, validation.

pub mod client_ip_allowlist;
pub mod consumer_restriction;
pub mod cors;
pub mod csrf;
pub mod geoip_restriction;
pub mod request_validation;
pub mod restrictions;
pub mod threat_protection;
