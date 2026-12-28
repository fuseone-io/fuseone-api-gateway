// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import "go.uber.org/zap"

func nopLogger() *zap.Logger { return zap.NewNop() }
