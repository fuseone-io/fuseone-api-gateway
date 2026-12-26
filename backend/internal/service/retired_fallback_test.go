// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

type unavailableDefault struct {
	fakeEnvs
	err error
}

func (u unavailableDefault) GetDefault(context.Context) (*model.Environment, error) {
	return nil, u.err
}

func TestReviewNoHTTPAfterRetirement(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"absent", nil}, {"database_error", errors.New("read failed")}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Write([]byte("{}"))
			}))
			defer srv.Close()
			ctx := context.Background()
			reg := NewAPISIXClientRegistry(unavailableDefault{err: tc.err}, &config.APISIXConfig{AdminURL: srv.URL, ControlURL: srv.URL}, zap.NewNop())
			reg.SetStore(newMemStore(uuid.New()))
			if client, err := reg.GetClient(ctx, uuid.Nil); err == nil {
				if _, err := client.Update(ctx, "routes", "42", []byte("{}")); err == nil {
					t.Error("write succeeded without a default environment")
				}
			}
			if _, err := reg.Fallback().List(ctx, "routes"); err == nil {
				t.Error("read succeeded without a default environment")
			}
			if _, err := reg.Fallback().GetUpstreamHealth(ctx); err == nil {
				t.Error("health succeeded without a default environment")
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("sent %d requests to the retired APISIX endpoints", n)
			}
		})
	}
}
