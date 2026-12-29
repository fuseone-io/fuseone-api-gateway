// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/metrics"
	"github.com/fuseone/event-gateway/internal/repository"
)

// A successful GET after a redirect does not confirm the webhook POST.
func TestSenderDoesNotAcceptRedirectAsDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hook" {
			http.Redirect(w, r, "/home", http.StatusFound)
			return
		}
		t.Logf("redirect target received %s with %d bytes", r.Method, r.ContentLength)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	sub := testSub()
	sub.URL = srv.URL + "/hook"
	box := &memOutbox{sub: &sub}
	sender := NewSender(box, metrics.NewCollector(), zap.NewNop())
	d := repository.OutboxDelivery{ID: uuid.New(), SubscriptionID: sub.ID, EventApiID: sub.EventApiID, Payload: []byte(`{"n":17}`)}
	sender.send(context.Background(), d)
	if got := fmt.Sprint(box.got()); !strings.Contains(got, "retry 302") {
		t.Fatalf("expected retry after HTTP 302, got %s", got)
	}
}
