// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func serviceAccountFixture(t *testing.T) (*exchange, string, string, string) {
	t.Helper()
	x := newExchange(t)
	_, session := x.user("operator", "service_accounts:read", "service_accounts:write", "routes:read")
	var role string
	if err := x.pool.QueryRow(context.Background(), `INSERT INTO roles (name, permissions)
        VALUES ('pipeline-reader','["routes:read"]') RETURNING id`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	row := x.call("POST", "/service-accounts", session, "", map[string]string{
		"username": "bot", "display_name": "Pipeline", "role_id": role,
	}, 201).data(t)
	return x, session, role, "/service-accounts/" + row["id"].(string)
}

func TestServiceAccountVersionedLengthsBeforeTrim(t *testing.T) {
	x, session, role, path := serviceAccountFixture(t)
	for _, tc := range []struct {
		key   string
		limit int
	}{{"username", 100}, {"display_name", 255}, {"description", 500}} {
		value := strings.Repeat("🧰", tc.limit)
		body := map[string]string{"username": "review-" + tc.key, "display_name": "Pipeline", "role_id": role}
		body[tc.key] = value + " "
		x.call("POST", "/service-accounts", session, "", body, 400)
		body[tc.key] = value
		row := x.call("POST", "/service-accounts", session, "", body, 201).data(t)
		if row[tc.key] != value {
			t.Errorf("%s at the limit was changed", tc.key)
		}
		if tc.key != "username" {
			x.call("PATCH", path, session, "", map[string]string{tc.key: " " + value}, 400)
			x.call("PATCH", path, session, "", map[string]string{tc.key: value}, 200)
		}
	}
}

func TestServiceAccountContractNeedsAChange(t *testing.T) {
	x, session, _, path := serviceAccountFixture(t)
	for _, body := range []string{`{}`, `{"is_active":false}`, `{"username":"different"}`, `{"status":null}`} {
		if x.s.fits(t, "#/components/schemas/UpdateServiceAccountRequest", []byte(body)) == nil {
			t.Errorf("PATCH schema admits %s without an editable value", body)
		}
		x.call("PATCH", path, session, "", body, 400)
	}
	x.call("PATCH", path, session, "", `{"description":""}`, 200)
	x.call("PATCH", path, session, "", `{"status":"suspended","future_key":true}`, 200)
}

func TestServiceAccountIdentifiersMatchTheirUUIDSchema(t *testing.T) {
	x, session, _, path := serviceAccountFixture(t)
	bare := func(s string) string { return strings.ReplaceAll(s, "-", "") }
	name := "/service-accounts/"
	short := name + bare(strings.TrimPrefix(path, name))
	x.call("GET", short, session, "", nil, 400)
	x.call("PATCH", short, session, "", `{"description":"wrong target"}`, 400)
	x.call("DELETE", path+"/tokens/"+bare(uuid.NewString()), session, "", nil, 400)
	x.call("DELETE", short, session, "", nil, 400)
	row := x.call("GET", path, session, "", nil, 200).data(t)
	if row["description"] != "" || row["status"] != "active" {
		t.Error("invalid ID changed the service account")
	}
}

func TestServiceAccountContractScopesTokenIssuance(t *testing.T) {
	x, session, _, path := serviceAccountFixture(t)
	endpoint := path + "/tokens"
	op, _ := x.s.match("POST", base+endpoint)
	created, _ := x.s.response(op, 201)
	if obj(obj(obj(created["headers"])["Cache-Control"])["schema"])["const"] != "no-store" {
		t.Error("token response must declare Cache-Control: no-store")
	}
	body := map[string]any{"permissions": []string{"routes:read"}, "name": "ci", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	raw, _ := json.Marshal(body)
	w := send(x, "POST", endpoint, session, string(raw))
	if w.Code != 201 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing no-store response")
	}
	var answer struct{ Data struct{ ID, Token string } }
	if json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Data.Token == "" {
		t.Fatal("token not issued")
	}
	for _, tc := range []struct{ method, path string }{{"GET", "/api-tokens"}, {"GET", "/api-tokens/" + answer.Data.ID}, {"DELETE", "/api-tokens/" + answer.Data.ID}} {
		op, _ := x.s.match(tc.method, base+tc.path)
		if op.Op["x-fuseone-person-required"] != true {
			t.Errorf("%s does not declare the person requirement", op.key())
		}
		x.call(tc.method, tc.path, answer.Data.Token, "", nil, 403)
	}
	x.call("GET", "/auth/me", answer.Data.Token, "", nil, 200)
}
