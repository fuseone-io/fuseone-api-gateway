// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	nats "github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/service"
	"github.com/fuseone/event-gateway/internal/stream"
)

type staticAPIs []repository.EventApiWithConnection

func (s staticAPIs) ListActive(context.Context) ([]repository.EventApiWithConnection, error) {
	return s, nil
}

// Two Event APIs whose subjects share a JetStream stream: each one sees,
// and resets, only the groups of its own subject.
func TestConsumerGroupsOfASharedStream(t *testing.T) {
	url := os.Getenv("TEST_NATS_URL")
	if url == "" {
		t.Skip("TEST_NATS_URL not set")
	}
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "cg" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	name := "SHARED_" + prefix
	if _, err := js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{prefix + ".>"}, Storage: nats.MemoryStorage}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = js.DeleteStream(name) })
	a, b := prefix+".a", prefix+".b"
	for durable, subject := range map[string]string{"eg-a": a, "eg-b": b} {
		if _, err := js.AddConsumer(name, &nats.ConsumerConfig{
			Durable: durable, FilterSubject: subject, AckPolicy: nats.AckExplicitPolicy, DeliverPolicy: nats.DeliverAllPolicy,
		}); err != nil {
			t.Fatal(err)
		}
	}

	conn := model.StreamConnection{ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url}, NATSJetStream: true}
	api := func(topic string) repository.EventApiWithConnection {
		return repository.EventApiWithConnection{
			EventApi:   model.EventApi{ID: uuid.New(), Slug: topic, TopicName: topic, ConsumerGroupPrefix: "eg-", Status: "active"},
			Connection: conn,
		}
	}
	apiA, apiB := api(a), api(b)
	pool := stream.NewProviderPool(stream.Settings{}, zap.NewNop())
	defer pool.Close()
	configs := service.NewConfigManager(staticAPIs{apiA, apiB}, pool, zap.NewNop())
	if err := configs.LoadAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := NewConsumerGroupsHandler(configs, zap.NewNop())
	r := chi.NewRouter()
	r.Get("/event-apis/{id}/consumer-groups/{groupId}", h.Describe)
	r.Post("/event-apis/{id}/consumer-groups/{groupId}/reset", h.ResetOffsets)
	call := func(method, path, body string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code
	}
	base := "/event-apis/" + apiA.ID.String() + "/consumer-groups/"

	for group, want := range map[string]int{"eg-a": http.StatusOK, "eg-b": http.StatusNotFound, "eg-none": http.StatusNotFound} {
		if got := call("GET", base+group, ""); got != want {
			t.Errorf("describe %s: %d, want %d", group, got, want)
		}
	}
	if got := call("POST", base+"eg-b/reset", `{"strategy":"latest"}`); got != http.StatusConflict {
		t.Errorf("reset of the other subject's group: %d, want 409", got)
	}
	info, err := js.ConsumerInfo(name, "eg-b", nats.MaxWait(5*time.Second))
	if err != nil || info.Config.FilterSubject != b || info.Config.DeliverPolicy != nats.DeliverAllPolicy {
		t.Fatalf("the other subject's group changed: %+v %v", info, err)
	}
	if got := call("POST", base+"eg-a/reset", `{"strategy":"latest"}`); got != http.StatusOK {
		t.Errorf("reset of its own group: %d", got)
	}
}

// An Event API whose subject has no durable consumer yet answers an empty
// list, not null: the console reads the list's length.
func TestConsumerGroupsOfASubjectWithoutGroups(t *testing.T) {
	url := os.Getenv("TEST_NATS_URL")
	if url == "" {
		t.Skip("TEST_NATS_URL not set")
	}
	subject := "cgnone" + strings.ReplaceAll(uuid.NewString()[:8], "-", "") + ".orders"
	api := repository.EventApiWithConnection{
		EventApi:   model.EventApi{ID: uuid.New(), Slug: "orders", TopicName: subject, ConsumerGroupPrefix: "eg-", Status: "active"},
		Connection: model.StreamConnection{ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url}, NATSJetStream: true},
	}
	pool := stream.NewProviderPool(stream.Settings{}, zap.NewNop())
	defer pool.Close()
	configs := service.NewConfigManager(staticAPIs{api}, pool, zap.NewNop())
	if err := configs.LoadAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Get("/event-apis/{id}/consumer-groups", NewConsumerGroupsHandler(configs, zap.NewNop()).List)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/event-apis/"+api.ID.String()+"/consumer-groups", nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"data":[]}` {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
}
