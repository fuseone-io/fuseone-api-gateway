// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

// SetPlanProjectionBudget sets the size a projection may reach, for a test;
// the returned function puts the previous one back.
func SetPlanProjectionBudget(n int) (restore func()) {
	prev := planProjectionBudget
	planProjectionBudget = n
	return func() { planProjectionBudget = prev }
}
