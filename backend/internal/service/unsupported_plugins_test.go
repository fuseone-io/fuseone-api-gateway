// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// apiWithPolicies is an API whose one flow has these policies.
func (f graphqlFixture) apiWithPolicies(t *testing.T, policies string) *model.ApiDefinition {
	t.Helper()
	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","endpoint":{"nodes":{"example:80":1}},` +
			`"flows":[{"id":"f1","name":"lambda","entrypoint":{"uri":"/fn","methods":["POST"]},"policies":` + policies + `}]}`)}
	if err := f.defs.Create(f.ctx, api); err != nil {
		t.Fatal(err)
	}
	return api
}

// A route with a plugin fuseone-gw does not run answers 503 to every
// request: the deploy refuses it, naming the plugin and the flow, before
// anything is written.
func TestDeployRefusesUnsupportedPlugins(t *testing.T) {
	f := newGraphQLFixture(t)
	api := f.apiWithPolicies(t, `[{"name":"key-auth","enabled":true,"config":{}},`+
		`{"name":"serverless-pre-function","enabled":true,"config":{"phase":"access","functions":["return function() end"]}}]`)
	_, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil)
	if !errors.Is(err, ErrUnsupportedPlugin) {
		t.Fatalf("deploy: %v", err)
	}
	if !strings.Contains(err.Error(), "serverless-pre-function") || !strings.Contains(err.Error(), `"lambda"`) {
		t.Fatalf("error does not name the plugin and the flow: %v", err)
	}
	if n, s := f.count(t, "routes"), f.count(t, "services"); n != 0 || s != 0 {
		t.Fatalf("written: %d routes, %d services", n, s)
	}
}

// A disabled policy is not sent to the gateway, so it does not block.
func TestDeployIgnoresDisabledUnsupportedPlugins(t *testing.T) {
	f := newGraphQLFixture(t)
	api := f.apiWithPolicies(t, `[{"name":"datadog","enabled":false,"config":{}}]`)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if n := f.count(t, "routes"); n != 1 {
		t.Fatalf("%d routes", n)
	}
}

// Every plugin the gateway builds deploys.
func TestDeployAcceptsEverySupportedPlugin(t *testing.T) {
	for _, name := range FuseoneGatewayPlugins {
		if err := refuseUnsupportedPlugins(json.RawMessage(`{"flows":[{"name":"f","policies":[{"name":"` + name + `","enabled":true}]}]}`)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
