// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"testing"
)

func TestServiceAccountRoleMetadataFitsTheContract(t *testing.T) {
	for _, tc := range []struct {
		name, permissions string
		want              []string
	}{
		{"empty", "null", []string{}},
		{"custom", `["routes:read","team-reports:read"]`, []string{"routes:read", "team-reports:read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, session, role, path := serviceAccountFixture(t)
			// The role editor accepts strings outside the token permission grammar.
			// A read must preserve those entries without granting anything.
			if _, err := x.pool.Exec(context.Background(), "UPDATE roles SET permissions=$1::jsonb WHERE id=$2", tc.permissions, role); err != nil {
				t.Fatal(err)
			}
			row := x.call("GET", path, session, "", nil, 200).data(t)
			got, ok := row["role_permissions"].([]any)
			if !ok || len(got) != len(tc.want) {
				t.Fatalf("role_permissions = %v, want array %v", got, tc.want)
			}
			for i, p := range tc.want {
				if got[i] != p {
					t.Errorf("permission %d = %v, want %s", i, got[i], p)
				}
			}
			x.call("GET", "/service-accounts", session, "", nil, 200)
		})
	}
}
