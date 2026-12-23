// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fuseone/api-gateway/internal/controlplane/pki"
)

const (
	caCertFile     = "ca.crt"
	caKeyFile      = "ca.key"
	serverCertFile = "server.crt"
	serverKeyFile  = "server.key"
)

func flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

// dirFlag is where the CA and the server certificate live.
func dirFlag(fs *flag.FlagSet) *string {
	def := os.Getenv("CONTROL_PLANE_PKI_DIR")
	if def == "" {
		def = "pki"
	}
	return fs.String("dir", def, "directory of the CA and server certificate (CONTROL_PLANE_PKI_DIR)")
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// writeFile writes data with mode; with exclusive it never replaces a file.
func writeFile(path string, data []byte, mode os.FileMode, exclusive bool) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if exclusive {
		flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, mode)
	if err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func caInit(args []string, out io.Writer) error {
	fs := flags("ca init")
	dir := dirFlag(fs)
	name := fs.String("name", "FuseOne API Gateway control plane CA", "the CA's common name")
	validity := fs.Int("days", 3650, "validity in days")
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, f := range []string{caCertFile, caKeyFile} {
		if _, err := os.Stat(filepath.Join(*dir, f)); err == nil {
			return fmt.Errorf("%s already exists: a new CA would orphan every certificate it issued", filepath.Join(*dir, f))
		}
	}
	ca, err := pki.NewCA(*name, days(*validity))
	if err != nil {
		return err
	}
	certPEM, keyPEM, err := ca.PEM()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(*dir, caKeyFile), keyPEM, 0o600, true); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(*dir, caCertFile), certPEM, 0o644, true); err != nil {
		return err
	}
	fmt.Fprintf(out, "CA written to %s (keep %s secret)\n", *dir, caKeyFile)
	return nil
}

func loadCA(dir string) (*pki.CA, []byte, error) {
	certPEM, err := os.ReadFile(filepath.Join(dir, caCertFile))
	if err != nil {
		return nil, nil, fmt.Errorf("reading the CA (run \"control-plane ca init\" first): %w", err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, caKeyFile))
	if err != nil {
		return nil, nil, err
	}
	ca, err := pki.LoadCA(certPEM, keyPEM)
	return ca, certPEM, err
}

func serverCert(args []string, out io.Writer) error {
	fs := flags("server-cert")
	dir := dirFlag(fs)
	hosts := fs.String("hosts", "", "comma-separated names and IPs data planes reach the control plane by")
	validity := fs.Int("days", 365, "validity in days")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var list []string
	for _, h := range strings.Split(*hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			list = append(list, h)
		}
	}
	if len(list) == 0 {
		return errors.New("--hosts is required")
	}
	ca, _, err := loadCA(*dir)
	if err != nil {
		return err
	}
	certPEM, keyPEM, err := ca.IssueServer(list, days(*validity))
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(*dir, serverKeyFile), keyPEM, 0o600, false); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(*dir, serverCertFile), certPEM, 0o644, false); err != nil {
		return err
	}
	fmt.Fprintf(out, "server certificate for %s written to %s\n", strings.Join(list, ", "), *dir)
	return nil
}

var dataPlaneName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

func parseCert(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, errors.New("no certificate in PEM")
	}
	return x509.ParseCertificate(block.Bytes)
}
