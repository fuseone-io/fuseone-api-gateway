// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package openapi holds the contracts of the versioned admin API.
package openapi

import _ "embed"

// V1 is the OpenAPI document of /api/v1.
//
//go:embed v1.yaml
var V1 []byte
