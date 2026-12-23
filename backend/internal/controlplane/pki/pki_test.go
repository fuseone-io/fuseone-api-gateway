// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"
)

func parse(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("no PEM block")
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pool(ca *CA) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.Cert)
	return p
}

func TestDataPlaneCertificatesAreForClientAuthOnly(t *testing.T) {
	ca, err := NewCA("test CA", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, serial, err := ca.IssueDataPlane("edge-1", "production", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("key does not match: %v", err)
	}
	c := parse(t, certPEM)
	if c.Subject.CommonName != "edge-1" || len(c.Subject.OrganizationalUnit) != 1 ||
		c.Subject.OrganizationalUnit[0] != "production" {
		t.Fatalf("subject %v", c.Subject)
	}
	if SerialOf(c) != serial {
		t.Fatalf("serial %s, reported %s", SerialOf(c), serial)
	}
	opts := x509.VerifyOptions{Roots: pool(ca), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if _, err := c.Verify(opts); err != nil {
		t.Fatalf("not valid for client auth: %v", err)
	}
	opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	if _, err := c.Verify(opts); err == nil {
		t.Fatal("a data plane certificate must not serve TLS")
	}
}

func TestServerCertificateCoversItsHosts(t *testing.T) {
	ca, _ := NewCA("test CA", time.Hour)
	certPEM, keyPEM, err := ca.IssueServer([]string{"control-plane", "127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatal(err)
	}
	c := parse(t, certPEM)
	for _, host := range []string{"control-plane", "127.0.0.1"} {
		if _, err := c.Verify(x509.VerifyOptions{Roots: pool(ca), DNSName: host}); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
	if _, err := c.Verify(x509.VerifyOptions{Roots: pool(ca), DNSName: "other"}); err == nil {
		t.Error("valid for a host it was not issued for")
	}
}

func TestCARoundTripsThroughPEM(t *testing.T) {
	ca, _ := NewCA("test CA", time.Hour)
	certPEM, keyPEM, err := ca.PEM()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadCA(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	dp, _, _, err := loaded.IssueDataPlane("edge-1", "production", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	opts := x509.VerifyOptions{Roots: pool(ca), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if _, err := parse(t, dp).Verify(opts); err != nil {
		t.Fatalf("issued by the reloaded CA, not trusted by the original: %v", err)
	}
}

func TestSerialsDiffer(t *testing.T) {
	ca, _ := NewCA("test CA", time.Hour)
	_, _, a, _ := ca.IssueDataPlane("a", "e", time.Hour)
	_, _, b, _ := ca.IssueDataPlane("a", "e", time.Hour)
	if a == b {
		t.Fatal("two certificates share a serial")
	}
}
