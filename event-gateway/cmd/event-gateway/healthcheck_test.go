// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProbeAcceptsOnlySuccess(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	if err := probe(srv.URL+"/health", time.Second); err != nil {
		t.Fatalf("200: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := probe(srv.URL+"/health", time.Second); err == nil {
		t.Fatal("503 accepted")
	}
	if err := probe(srv.URL+"/other", time.Second); err == nil {
		t.Fatal("404 accepted")
	}
}

func TestProbeFailsWhenNothingAnswers(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	if err := probe("http://"+addr+"/health", time.Second); err == nil {
		t.Fatal("closed port accepted")
	}
}

func TestProbeGivesUpOnASilentServer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	if err := probe(srv.URL+"/health", 100*time.Millisecond); err == nil {
		t.Fatal("silent server accepted")
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("waited %v", waited)
	}
}

func TestHealthURLIsLocal(t *testing.T) {
	if got := healthURL(8090); got != "http://127.0.0.1:8090/health" {
		t.Fatalf("got %q", got)
	}
}
