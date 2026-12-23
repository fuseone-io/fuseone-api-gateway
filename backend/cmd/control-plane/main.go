// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Command control-plane streams each environment's gateway configuration,
// kept in Postgres, to its fuseone-gw data planes over mutually
// authenticated gRPC, and manages the certificates those data planes use.
//
//	control-plane ca init       create the control plane's CA
//	control-plane server-cert   issue the gRPC server's certificate
//	control-plane dp issue      issue and register a data plane certificate
//	control-plane dp revoke     revoke a data plane, ending its stream
//	control-plane dp list       list an environment's data planes
//	control-plane import        copy an environment's config from APISIX
//	control-plane serve         run the gRPC server
//
// The database is the gateway-api's: --database-url, else DATABASE_URL, else
// the gateway-api configuration (config.yaml and DATABASE_* variables).
// The gateway-api applies the migrations; the control plane only checks them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "control-plane:", err)
		}
		os.Exit(1)
	}
}

const usage = `usage: control-plane <command> [flags]

commands:
  ca init       create the control plane's CA (ca.crt, ca.key) in --dir
  server-cert   issue the gRPC server's certificate for --hosts
  dp issue      issue and register a certificate for data plane --name of --env
  dp revoke     revoke data plane --name of --env, ending its stream
  dp list       list the data planes of --env
  import        copy --env's gateway configuration from its APISIX into Postgres
  serve         stream configurations to data planes

run "control-plane <command> -h" for a command's flags`

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "ca", "dp":
		if len(rest) == 0 {
			return errors.New(usage)
		}
		cmd, rest = cmd+" "+rest[0], rest[1:]
	}
	switch cmd {
	case "ca init":
		return caInit(rest, out)
	case "server-cert":
		return serverCert(rest, out)
	case "dp issue":
		return dpIssue(ctx, rest, out)
	case "dp revoke":
		return dpRevoke(ctx, rest, out)
	case "dp list":
		return dpList(ctx, rest, out)
	case "import":
		return importConfig(ctx, rest, out)
	case "serve":
		return serve(ctx, rest, out)
	case "help", "-h", "--help":
		fmt.Fprintln(out, usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

func newLogger() *zap.Logger {
	logger, err := zap.NewProduction()
	if err != nil {
		return zap.NewNop()
	}
	return logger
}
