// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/controlplane"
	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/service"
)

func dbFlag(fs *flag.FlagSet) *string {
	return fs.String("database-url", os.Getenv("DATABASE_URL"),
		"Postgres DSN (DATABASE_URL); default: the gateway-api configuration")
}

// openDB connects to the gateway-api's database and checks it is migrated.
func openDB(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if dsn == "" {
		cfg, err := config.Load()
		if err != nil {
			return nil, fmt.Errorf("loading configuration: %w", err)
		}
		dsn = cfg.Database.DSN()
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	var migrated bool
	err = pool.QueryRow(ctx, `SELECT to_regclass('data_planes') IS NOT NULL
		AND to_regclass('gateway_resources') IS NOT NULL`).Scan(&migrated)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("connecting to the database: %w", err)
	}
	if !migrated {
		pool.Close()
		return nil, errors.New("the database is not migrated: start the gateway-api once, it applies the migrations")
	}
	// The control plane reads what the gateway-api of the same version
	// migrated: upgrade the gateway-api first.
	pending, err := database.Pending(ctx, pool)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("reading the applied migrations: %w", err)
	}
	if len(pending) > 0 {
		pool.Close()
		return nil, fmt.Errorf("the database is %d migration(s) behind this control plane (%s): "+
			"start the gateway-api of the same version first, it applies them", len(pending), strings.Join(pending, ", "))
	}
	return pool, nil
}

func environment(ctx context.Context, pool *pgxpool.Pool, slug string) (*model.Environment, error) {
	if slug == "" {
		return nil, errors.New("--env is required")
	}
	env, err := repository.NewEnvironmentRepository(pool).GetBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if env == nil {
		return nil, fmt.Errorf("no environment %q", slug)
	}
	return env, nil
}

func dpIssue(ctx context.Context, args []string, out io.Writer) error {
	fs := flags("dp issue")
	dir, db := dirFlag(fs), dbFlag(fs)
	envSlug := fs.String("env", "", "the data plane's environment (slug)")
	name := fs.String("name", "", "the data plane's name, unique among the environment's active ones")
	outDir := fs.String("out", ".", "where to write <name>.crt, <name>.key and ca.crt")
	validity := fs.Int("days", 365, "validity in days")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !dataPlaneName.MatchString(*name) {
		return errors.New("--name is required: letters, digits, '.', '_' and '-', up to 63")
	}
	ca, caPEM, err := loadCA(*dir)
	if err != nil {
		return err
	}
	pool, err := openDB(ctx, *db)
	if err != nil {
		return err
	}
	defer pool.Close()
	env, err := environment(ctx, pool, *envSlug)
	if err != nil {
		return err
	}
	certPEM, keyPEM, serial, err := ca.IssueDataPlane(*name, env.Slug, days(*validity))
	if err != nil {
		return err
	}
	cert, err := parseCert(certPEM)
	if err != nil {
		return err
	}
	if _, err := repository.NewDataPlaneRepository(pool).Register(ctx, env.ID, *name, serial, cert.NotAfter); err != nil {
		return fmt.Errorf("registering %s (an active data plane of that name? revoke it first): %w", *name, err)
	}
	if err := os.MkdirAll(*outDir, 0o700); err != nil {
		return err
	}
	files := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{*name + ".key", keyPEM, 0o600},
		{*name + ".crt", certPEM, 0o644},
		{caCertFile, caPEM, 0o644},
	}
	for _, f := range files {
		if err := writeFile(filepath.Join(*outDir, f.name), f.data, f.mode, false); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "data plane %s of %s: serial %s, valid until %s, files in %s\n",
		*name, env.Slug, serial, cert.NotAfter.UTC().Format(time.DateOnly)+" UTC", *outDir)
	return nil
}

func dpRevoke(ctx context.Context, args []string, out io.Writer) error {
	fs := flags("dp revoke")
	db := dbFlag(fs)
	envSlug := fs.String("env", "", "the data plane's environment (slug)")
	name := fs.String("name", "", "the data plane's name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pool, err := openDB(ctx, *db)
	if err != nil {
		return err
	}
	defer pool.Close()
	env, err := environment(ctx, pool, *envSlug)
	if err != nil {
		return err
	}
	serials, err := repository.NewDataPlaneRepository(pool).Revoke(ctx, env.ID, *name)
	if err != nil {
		return err
	}
	if len(serials) == 0 {
		return fmt.Errorf("no active data plane %q in %s", *name, env.Slug)
	}
	fmt.Fprintf(out, "revoked %s of %s (serial %s)\n", *name, env.Slug, strings.Join(serials, ", "))
	return nil
}

func dpList(ctx context.Context, args []string, out io.Writer) error {
	fs := flags("dp list")
	db := dbFlag(fs)
	envSlug := fs.String("env", "", "the environment (slug)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pool, err := openDB(ctx, *db)
	if err != nil {
		return err
	}
	defer pool.Close()
	env, err := environment(ctx, pool, *envSlug)
	if err != nil {
		return err
	}
	dps, err := repository.NewDataPlaneRepository(pool).List(ctx, env.ID)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSERIAL\tEXPIRES (UTC)\tSTATUS\tLAST SEEN (UTC)\tREVISION\tADDRESS\tVERSION")
	stamp := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.UTC().Format(time.DateTime)
	}
	for _, d := range dps {
		state := "active"
		if d.RevokedAt != nil {
			state = "revoked " + stamp(d.RevokedAt)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", d.Name, d.CertSerial,
			d.CertExpiresAt.UTC().Format(time.DateOnly), state, stamp(d.LastSeenAt), d.LastRevision,
			orDash(d.LastAddr), orDash(d.Version))
	}
	return w.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func importConfig(ctx context.Context, args []string, out io.Writer) error {
	fs := flags("import")
	db := dbFlag(fs)
	envSlug := fs.String("env", "", "the environment (slug) whose APISIX to copy")
	force := fs.Bool("force", false, "import into an environment on fuseone-gw, replacing its configuration")
	configKey := fs.String("config-key", os.Getenv("GATEWAY_CONFIG_KEY"),
		"passphrase the backend seals certificate keys and secret manager credentials with (GATEWAY_CONFIG_KEY); without it imported credentials are stored in clear")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pool, err := openDB(ctx, *db)
	if err != nil {
		return err
	}
	defer pool.Close()
	env, err := environment(ctx, pool, *envSlug)
	if err != nil {
		return err
	}
	if env.AdminURL == "" {
		return fmt.Errorf("environment %s has no admin URL", env.Slug)
	}
	if env.Engine == service.EngineFuseoneGW && !*force {
		return fmt.Errorf("environment %s is on fuseone-gw: its configuration is kept here, and an import "+
			"from APISIX would replace it (--force to do so)", env.Slug)
	}
	client := service.NewAPISIXClient(&config.APISIXConfig{AdminURL: env.AdminURL, APIKey: env.APIKey}, newLogger())
	if *configKey != "" {
		client.SetSealer(sealing.New(*configKey))
	} else {
		fmt.Fprintln(out, "warning: no GATEWAY_CONFIG_KEY: secret manager credentials are stored in clear")
	}
	store := repository.NewGatewayConfigRepository(pool)
	var target service.ConfigReplacer = store
	if env.Engine == service.EngineFuseoneGW {
		target = service.GatewayImport{GatewayConfigRepository: store}
	}
	rev, counts, err := service.ImportGatewayConfig(ctx, client, target, env.ID)
	if err != nil {
		return err
	}
	if n := counts["global_rules"]; env.Engine == service.EngineFuseoneGW && n > 0 {
		fmt.Fprintf(out, "  %d global rules are platform flows now\n", n)
	}
	fmt.Fprintf(out, "%s imported, revision %d\n", env.Slug, rev)
	for _, kind := range repository.ConfigKinds {
		fmt.Fprintf(out, "  %-16s %d\n", kind, counts[kind])
	}
	return nil
}

func serve(ctx context.Context, args []string, out io.Writer) error {
	fs := flags("serve")
	dir, db := dirFlag(fs), dbFlag(fs)
	listen := fs.String("listen", envOr("CONTROL_PLANE_LISTEN", ":9443"), "gRPC address (CONTROL_PLANE_LISTEN)")
	resync := fs.Duration("resync", 5*time.Minute, "reload every watched environment this often besides notifications")
	configKey := fs.String("config-key", os.Getenv("GATEWAY_CONFIG_KEY"),
		"passphrase the backend seals certificate keys and secret manager credentials with (GATEWAY_CONFIG_KEY); without it certificates reach the data planes without keys and sealed credentials are left out")
	geoipURL := fs.String("geoip-download-url", envOr("GEOIP_DOWNLOAD_URL", service.MaxMindDownloads),
		"where MaxMind serves its databases (GEOIP_DOWNLOAD_URL)")
	geoipEvery := fs.Duration("geoip-check-every", 10*time.Minute,
		"how often to see whether the GeoIP database is due (the console sets how often it is downloaded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	read := func(f string) ([]byte, error) { return os.ReadFile(filepath.Join(*dir, f)) }
	caPEM, err := read(caCertFile)
	if err != nil {
		return fmt.Errorf("reading the CA (run \"control-plane ca init\" first): %w", err)
	}
	certPEM, err := read(serverCertFile)
	if err != nil {
		return fmt.Errorf("reading the server certificate (run \"control-plane server-cert\" first): %w", err)
	}
	keyPEM, err := read(serverKeyFile)
	if err != nil {
		return err
	}
	tlsConf, err := controlplane.ServerTLS(certPEM, keyPEM, caPEM)
	if err != nil {
		return err
	}

	pool, err := openDB(ctx, *db)
	if err != nil {
		return err
	}
	defer pool.Close()
	logger := newLogger()
	defer logger.Sync() //nolint:errcheck // nothing to do about it

	var sealer *sealing.Sealer
	if *configKey != "" {
		sealer = sealing.New(*configKey)
	} else {
		logger.Warn("no GATEWAY_CONFIG_KEY: certificates are streamed without their keys")
	}
	snapshots := controlplane.Opened(repository.NewGatewayConfigRepository(pool), sealer,
		func(m string) { logger.Warn("certificate key not streamed", zap.String("why", m)) })
	dataPlanes := repository.NewDataPlaneRepository(pool)
	hub := controlplane.NewHub(snapshots)
	// a revocation notified while the listener was away still ends its
	// streams, at the listener's next reload
	hub.WatchRevocations(dataPlanes)
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsConf)),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: time.Minute, Timeout: 20 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 20 * time.Second, PermitWithoutStream: true}),
	)
	server := controlplane.NewServer(hub, dataPlanes, logger)
	// The GeoIP database: downloaded from MaxMind as the console set it up,
	// kept in Postgres, streamed to every data plane.
	geoipRepo := repository.NewGeoipRepository(pool)
	updater := service.NewGeoipUpdater(geoipRepo, sealer, logger)
	updater.BaseURL = *geoipURL
	server.Geoip = controlplane.NewGeoipHub(geoipRepo, logger)
	pb.RegisterConfigDiscoveryServer(srv, server)

	lis, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go updater.Run(ctx, *geoipEvery)
	go server.Geoip.Run(ctx, 30*time.Second)
	listening := make(chan struct{})
	go func() {
		defer close(listening)
		controlplane.Listen(ctx, pool.Config().ConnString(), hub, *resync, logger, nil)
	}()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	logger.Info("control plane serving", zap.String("addr", lis.Addr().String()))
	fmt.Fprintf(out, "serving on %s\n", lis.Addr())

	select {
	case <-ctx.Done():
		srv.Stop()
		<-served
		<-listening
		return nil
	case err := <-served:
		cancel()
		<-listening
		return err
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
