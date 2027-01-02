// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/controlplane/pki"
	"github.com/fuseone/api-gateway/internal/repository"
)

// DataPlanes is what the server needs of the data plane registry.
type DataPlanes interface {
	BySerial(ctx context.Context, serial string) (*repository.DataPlane, error)
	Seen(ctx context.Context, id uuid.UUID, c repository.Contact) error
	// RecordHealth replaces the data plane's health report.
	RecordHealth(ctx context.Context, id uuid.UUID, checkers []repository.HealthChecker) error
}

// Streams is the registry of streams (repository.StreamRepository).
type Streams interface {
	// Open makes a stream its data plane's current one and records it:
	// nothing confirmed yet.
	Open(ctx context.Context, dp, env uuid.UUID, c repository.Contact, s repository.StreamOpen) error
	// Sent records the revision a stream was sent.
	Sent(ctx context.Context, stream uuid.UUID, revision int64) error
	// Report records what a stream's data plane serves; true when the
	// stream is its data plane's current one.
	Report(ctx context.Context, r repository.StreamReport) (bool, error)
	Close(ctx context.Context, stream uuid.UUID) error
}

// ServerTLS is the control plane's TLS: 1.3 only, the client certificate
// required and verified against the control plane's CA, and the hybrid
// post-quantum key exchange X25519MLKEM768 preferred.
func ServerTLS(certPEM, keyPEM, caPEM []byte) (*tls.Config, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("no CA certificate in the CA PEM")
	}
	return &tls.Config{
		Certificates:     []tls.Certificate{pair},
		ClientCAs:        pool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256},
	}, nil
}

// Server serves ConfigDiscovery.
type Server struct {
	pb.UnimplementedConfigDiscoveryServer
	hub      *Hub
	dps      DataPlanes
	streams  Streams
	presence *Presence
	logger   *zap.Logger
	// ReportWait is how long a report waits for the send it may answer to
	// be recorded; then it is refused as Unavailable, to come again.
	ReportWait time.Duration
	// Heartbeat is how often a live stream's contact is recorded.
	Heartbeat time.Duration
	// Geoip, when set, is the GeoIP database WatchGeoip streams; without
	// it the stream stays quiet.
	Geoip *GeoipHub
	// Plans, when set, serves the streams that announce api-plans: the
	// plans variant, its access generation and leases. Without it such a
	// stream is served as any other.
	Plans PlanSource
	// RenewEvery is how often a plans stream's lease is renewed; 0: a
	// third of the accepted window.
	RenewEvery time.Duration
	// MaxVariantBytes bounds a plans snapshot as sent; 0: the default.
	MaxVariantBytes int
	// MaxHold bounds how long a revision waits for its projection; 0:
	// the default.
	MaxHold time.Duration

	// oversized: environments whose plans message was over the size a
	// data plane takes, each read again only after its wait.
	oversized sync.Map // uuid.UUID -> *oversize
}

// oversize is an environment's plans message found over the size a data
// plane takes, for what state, how many times in a row, and until when
// the replica does not read it again. Its streams share it.
type oversize struct {
	mu       sync.Mutex
	state    repository.LeaseState
	attempts int
	next     time.Time
}

// oversizeWait is the wait after the attempt-th oversized read: 1 s
// doubled each time, up to MaxProjectionWait, less a random part of this
// replica's own.
func oversizeWait(attempt int) time.Duration {
	d := time.Second << min(attempt-1, 30)
	if d <= 0 || d > MaxProjectionWait {
		d = MaxProjectionWait
	}
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

// sameRead tells that b is the state a was read at: same revision,
// generations and generation row.
func sameRead(a, b repository.LeaseState) bool {
	return a.ConfigRevision == b.ConfigRevision && a.Materialized == b.Materialized &&
		a.Desired == b.Desired && a.Incarnation == b.Incarnation
}

// waitOversized tells whether env's plans message is to be left unread
// now: found over the size at this same state, within its wait. A changed
// state forgets it.
func (s *Server) waitOversized(ctx context.Context, env uuid.UUID) bool {
	o, ok := s.oversized.Load(env)
	if !ok {
		return false
	}
	st, err := s.Plans.LeaseState(ctx, env)
	if err != nil {
		return false
	}
	o.(*oversize).mu.Lock()
	defer o.(*oversize).mu.Unlock()
	if !sameRead(o.(*oversize).state, st) {
		s.oversized.Delete(env)
		return false
	}
	return time.Now().Before(o.(*oversize).next)
}

// tooLarge records env's message found over the size at state, and tells
// the wait before it is read again.
func (s *Server) tooLarge(env uuid.UUID, state repository.LeaseState) (int, time.Duration) {
	v, _ := s.oversized.LoadOrStore(env, &oversize{})
	o := v.(*oversize)
	o.mu.Lock()
	defer o.mu.Unlock()
	if !sameRead(o.state, state) {
		o.state, o.attempts = state, 0
	}
	if time.Now().Before(o.next) {
		return o.attempts, time.Until(o.next)
	}
	o.attempts++
	d := oversizeWait(o.attempts)
	o.next = time.Now().Add(d)
	return o.attempts, d
}

func (s *Server) maxHold() time.Duration {
	if s.MaxHold > 0 {
		return s.MaxHold
	}
	return DefaultMaxHold
}

func (s *Server) maxVariant() int {
	if s.MaxVariantBytes > 0 {
		return s.MaxVariantBytes
	}
	return DefaultMaxVariantBytes
}

// renewEvery is how often a lease of a window is renewed.
func (s *Server) renewEvery(window int) time.Duration {
	if s.RenewEvery > 0 {
		return s.RenewEvery
	}
	if window < 300 {
		window = 300
	}
	return time.Duration(window) * time.Second / 3
}

func NewServer(hub *Hub, dps DataPlanes, streams Streams, presence *Presence, logger *zap.Logger) *Server {
	return &Server{hub: hub, dps: dps, streams: streams, presence: presence, logger: logger,
		Heartbeat: time.Minute, ReportWait: 5 * time.Second}
}

// meta is what a data plane tells of itself, as kept and logged: valid
// UTF-8 without control characters, at most n bytes.
func meta(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return clipped(s, n)
}

var capabilityName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// maxCapabilities is the most capabilities of a stream kept.
const maxCapabilities = 32

// keptCapabilities is what is recorded of the capabilities a data plane
// announced: well-formed names, once each, sorted, the first 32. What
// a stream gets follows the request as sent, never this list.
func keptCapabilities(in []string) []string {
	out := []string{}
	for _, c := range in {
		if capabilityName.MatchString(c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), maxCapabilities)]
}

// dataPlane identifies the caller by its verified client certificate.
func (s *Server) dataPlane(ctx context.Context) (*repository.DataPlane, string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, "", status.Error(codes.Unauthenticated, "no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return nil, "", status.Error(codes.Unauthenticated, "a client certificate is required")
	}
	serial := pki.SerialOf(info.State.VerifiedChains[0][0])
	dp, err := s.dps.BySerial(ctx, serial)
	if err != nil {
		return nil, "", status.Error(codes.Unavailable, "data plane registry unavailable")
	}
	if dp == nil {
		return nil, "", status.Errorf(codes.PermissionDenied, "unknown data plane certificate %s", serial)
	}
	if dp.RevokedAt != nil {
		return nil, "", status.Errorf(codes.PermissionDenied, "certificate %s of %s is revoked", serial, dp.Name)
	}
	return dp, p.Addr.String(), nil
}

// Watch streams the data plane's environment: its current configuration,
// then every newer revision.
func (s *Server) Watch(req *pb.WatchRequest, stream pb.ConfigDiscovery_WatchServer) error {
	ctx := stream.Context()
	dp, addr, err := s.dataPlane(ctx)
	if err != nil {
		return err
	}
	sub, snap, err := s.hub.Subscribe(ctx, dp.EnvironmentID, dp.CertSerial)
	if err != nil {
		s.logger.Error("loading configuration", zap.String("environment", dp.EnvironmentSlug), zap.Error(err))
		return status.Error(codes.Unavailable, "configuration unavailable")
	}
	defer s.hub.Unsubscribe(sub)
	version, hostname, ports := meta(req.Version, 128), meta(req.Hostname, 255), meta(req.StreamPorts, 1024)
	s.logger.Info("data plane connected", zap.String("name", dp.Name),
		zap.String("environment", dp.EnvironmentSlug), zap.String("addr", addr),
		zap.Uint64("known_revision", req.KnownRevision), zap.String("version", version))

	// Each Watch call is a stream of its own: the data plane names it in
	// the reports of this call, and nothing carries over to the next one.
	streamID := uuid.New()
	contact := func(revision int64) repository.Contact {
		return repository.Contact{Stream: streamID.String(), Revision: revision, Addr: addr, Version: version,
			Hostname: hostname, StreamPorts: ports}
	}
	// What the stream gets depends on what its own request tells, never on
	// the certificate, an earlier stream or the version: a data plane that
	// does not enforce service bindings gets no bound consumer.
	bindings := slices.Contains(req.Capabilities, CapabilityServiceBinding)
	plans := s.Plans != nil && slices.Contains(req.Capabilities, CapabilityAPIPlans)
	form := repository.FormLegacy
	if bindings {
		form = repository.FormEnforcing
	}
	// A new stream: what a previous one confirmed is not this one's. Until
	// it is recorded nothing is sent, or its reports would land on the
	// previous stream's record: the data plane comes back later.
	instance := s.presence.Instance()
	if err := s.streams.Open(ctx, dp.ID, dp.EnvironmentID, contact(0), repository.StreamOpen{ID: streamID,
		Instance: instance, Capabilities: keptCapabilities(req.Capabilities), Form: form}); err != nil {
		if errors.Is(err, repository.ErrStreamRefused) {
			return status.Error(codes.PermissionDenied, "data plane registration changed")
		}
		s.logger.Warn("recording a data plane's stream", zap.String("name", dp.Name), zap.Error(err))
		return status.Error(codes.Unavailable, "data plane registry unavailable")
	}
	live := s.presence.track(streamID, dp.ID, dp.EnvironmentID, instance, addr)
	defer func() {
		s.presence.untrack(streamID)
		// Closed even when the call was cancelled: its own short deadline.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.streams.Close(cctx, streamID); err != nil {
			s.logger.Warn("recording the end of a data plane's stream", zap.String("name", dp.Name), zap.Error(err))
		}
	}()
	if !bindings {
		s.logger.Info("data plane did not announce service binding support, omitting bound consumers",
			zap.String("name", dp.Name), zap.String("environment", dp.EnvironmentSlug))
	}
	// prepare is the configuration snap's stream gets.
	prepare := func(snap Snapshot) (json.RawMessage, error) {
		config, err := snap.Config(bindings)
		if err != nil {
			// Never the configuration as read instead: it could hand a
			// credential without its binding.
			s.logger.Error("configuration not sent: it cannot be prepared for the data plane",
				zap.String("name", dp.Name), zap.String("environment", dp.EnvironmentSlug),
				zap.Int64("revision", snap.Revision), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "configuration unavailable")
		}
		withheld, inconsistent := snap.Withheld()
		if inconsistent > 0 {
			snap.warnOnce(func() {
				s.logger.Warn("consumers with a service binding that names no service are sent to no data plane",
					zap.String("environment", dp.EnvironmentSlug), zap.Int64("revision", snap.Revision),
					zap.Int("consumers", inconsistent))
			})
		}
		if !bindings && withheld > 0 {
			s.logger.Debug("bound consumers left out", zap.String("name", dp.Name),
				zap.Int64("revision", snap.Revision), zap.Int("consumers", withheld))
		}
		return config, nil
	}
	// transmit sends msg holding the stream's turn, after the last
	// revocation check. last, if set, runs under the turn right before
	// sending, and may withhold the message. A snapshot (record) is
	// recorded as sent; a renewal is not.
	transmit := func(msg *pb.ConfigSnapshot, record bool, last func() bool) (sendErr error) {
		// Wait for Report before the last revocation check. The registry
		// can change while a report is being recorded.
		select {
		case live.turn <- struct{}{}:
		case <-sub.Kicked():
			return status.Errorf(codes.PermissionDenied, "certificate of %s revoked", dp.Name)
		case <-live.gone:
			return status.Error(codes.Unavailable, "stream no longer recorded: open a new one")
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() {
			// Do not let a waiting report confirm a failed send.
			if sendErr != nil {
				live.end()
			}
			<-live.turn
		}()
		// A revocation may have committed before its notification arrived.
		current, _, err := s.dataPlane(ctx)
		if err != nil {
			return err
		}
		if current.ID != dp.ID || current.EnvironmentID != dp.EnvironmentID {
			return status.Error(codes.PermissionDenied, "data plane registration changed")
		}
		// The final lease read can block. Check the end signals after it.
		ready := last == nil || last()
		select {
		case <-sub.Kicked():
			return status.Errorf(codes.PermissionDenied, "certificate of %s revoked", dp.Name)
		case <-live.gone:
			return status.Error(codes.Unavailable, "stream no longer recorded: open a new one")
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if !ready {
			return nil
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
		if !record {
			return nil
		}
		// Not recorded, it could never be confirmed: the stream ends, and
		// the data plane comes back on a new one.
		if err := s.streams.Sent(ctx, streamID, int64(msg.Revision)); err != nil {
			s.logger.Warn("recording what a data plane was sent", zap.String("name", dp.Name), zap.Error(err))
			return status.Error(codes.Unavailable, "data plane registry unavailable")
		}
		live.recorded = true
		if err := s.dps.Seen(ctx, dp.ID, contact(int64(msg.Revision))); err != nil {
			s.logger.Warn("recording data plane contact", zap.String("name", dp.Name), zap.Error(err))
		}
		return nil
	}
	send := func(snap Snapshot) error {
		config, err := prepare(snap)
		if err != nil {
			return err
		}
		return transmit(&pb.ConfigSnapshot{Revision: uint64(snap.Revision),
			Environment: dp.EnvironmentSlug, Config: config, Stream: streamID.String()}, true, nil)
	}

	// Only Watch reads these. The matching report state lives under turn.
	var sentPlan repository.LeaseState
	var sentHash [sha256.Size]byte
	var sentProtection [32]byte
	sentAny, leased := false, false
	renew := time.NewTimer(time.Hour)
	renew.Stop()
	defer renew.Stop()
	// A revision held for its projection (see holds): since when, and the
	// timer that ends the longest wait.
	var heldSince time.Time
	hold := time.NewTimer(time.Hour)
	hold.Stop()
	defer hold.Stop()
	release := func(why string) {
		if heldSince.IsZero() {
			return
		}
		s.logger.Info("plans revision released", zap.String("name", dp.Name),
			zap.String("environment", dp.EnvironmentSlug), zap.String("why", why),
			zap.Duration("held", time.Since(heldSince)))
		heldSince = time.Time{}
		hold.Stop()
	}
	// confirmed tells, under the stream's turn, whether this stream
	// confirmed the lease it was sent.
	confirmed := func() (bool, error) {
		select {
		case live.turn <- struct{}{}:
		case <-sub.Kicked():
			return false, status.Errorf(codes.PermissionDenied, "certificate of %s revoked", dp.Name)
		case <-live.gone:
			return false, status.Error(codes.Unavailable, "stream no longer recorded: open a new one")
		case <-ctx.Done():
			return false, ctx.Err()
		}
		defer func() { <-live.turn }()
		return live.plan.leased && live.plan.confirmed, nil
	}

	// A tick also checks the full variant: a missing row, changed bytes or
	// an over-budget snapshot must not extend a previous lease. A notice
	// can send a new snapshot, never accelerate the renewal schedule.
	sendPlans := func(tick bool) error {
		unavailable := func() error {
			if !sentAny {
				return status.Error(codes.Unavailable, "configuration unavailable")
			}
			return nil
		}
		if s.waitOversized(ctx, dp.EnvironmentID) {
			return unavailable()
		}
		v, err := s.Plans.PlanVariant(ctx, dp.EnvironmentID)
		if err != nil {
			s.logger.Warn("reading the plans configuration", zap.String("environment", dp.EnvironmentSlug), zap.Error(err))
			return unavailable()
		}
		// Reports identify only the stream and the two counters. Never
		// reuse that identity after recovery, even for equal numbers.
		if sentAny && (v.State.Incarnation != sentPlan.Incarnation ||
			v.Revision < sentPlan.ConfigRevision || v.State.Materialized < sentPlan.Materialized) {
			return status.Error(codes.Unavailable, "configuration identity changed: open a new stream")
		}
		same := sentAny && v.Revision == sentPlan.ConfigRevision && v.State.Materialized == sentPlan.Materialized
		grant := v.Complete && v.Revision == v.State.ConfigRevision && v.State.Grantable() == nil
		if same && (!grant || leased && !tick) {
			return nil
		}
		// A revision published while the projection is pending would go
		// without a lease, and the stream would serve nothing under plans
		// until the next one. When this stream confirmed the lease of the
		// pair it serves, the plan kinds are those of that pair and
		// nothing that protects a call changed, that pair still stands
		// for the revision: hold it until configuration, generation and
		// lease can go together, for at most maxHold. Nothing is renewed,
		// sent or recorded meanwhile; the served lease keeps its deadline.
		if !same && !grant && holds(v, sentPlan, sentProtection, sentAny && leased) {
			ok, err := confirmed()
			if err != nil {
				return err
			}
			if ok {
				if heldSince.IsZero() {
					heldSince = time.Now()
					hold.Reset(s.maxHold())
					s.logger.Info("plans revision held until its projection", zap.String("name", dp.Name),
						zap.String("environment", dp.EnvironmentSlug), zap.Int64("revision", v.Revision),
						zap.Int64("serving", sentPlan.ConfigRevision), zap.Int64("generation", sentPlan.Materialized))
				}
				if time.Since(heldSince) < s.maxHold() {
					return nil
				}
				s.logger.Warn("plans revision held past the longest wait: sent without a lease",
					zap.String("name", dp.Name), zap.String("environment", dp.EnvironmentSlug),
					zap.Int64("revision", v.Revision), zap.Duration("held", time.Since(heldSince)))
			}
		}
		config, err := prepare(newSnapshot(repository.ConfigSnapshot{Revision: v.Revision, JSON: v.JSON}))
		if err != nil {
			return unavailable()
		}
		msg := &pb.ConfigSnapshot{Revision: uint64(v.Revision), Environment: dp.EnvironmentSlug, Config: config,
			Stream: streamID.String(), AccessGeneration: uint64(v.State.Materialized)}
		if grant {
			msg.Lease = leaseOf(v.State, dp.EnvironmentID)
		}
		if n := proto.Size(msg); n > s.maxVariant() {
			attempts, wait := s.tooLarge(dp.EnvironmentID, v.State)
			s.logger.Error("plans configuration not sent: over the size a data plane takes",
				zap.String("environment", dp.EnvironmentSlug), zap.Int64("revision", v.Revision),
				zap.Int64("generation", v.State.Materialized), zap.Int("bytes", n), zap.Int("limit", s.maxVariant()),
				zap.Int("attempts", attempts), zap.Duration("next_in", wait))
			return unavailable()
		}
		digest := sha256.Sum256(config)
		if same && digest != sentHash {
			return status.Error(codes.Unavailable, "configuration changed at the same revision and generation: open a new stream")
		}
		if same && leased {
			renewal := &pb.ConfigSnapshot{Environment: dp.EnvironmentSlug, Stream: streamID.String()}
			return transmit(renewal, false, func() bool {
				if !live.plan.confirmed {
					return false
				}
				// A Report or the registry lookup may have taken time.
				// Use only the authoritative read under this turn.
				st, err := s.Plans.LeaseState(ctx, dp.EnvironmentID)
				if err != nil || !sameGrant(live.plan.sent, st) {
					return false
				}
				renewal.LeaseRenewal = leaseOf(st, dp.EnvironmentID)
				return true
			})
		}
		// Initial send, a new pair, or recovery after a withheld grant.
		// In the last case retry only when a first lease can go with it.
		// A held revision whose lease the last read withdraws (a later
		// write moved the state) stays held: nothing is sent, recorded or
		// renewed, and the notice of that write decides again.
		kept := false
		err = transmit(msg, true, func() bool {
			if msg.Lease != nil {
				if st, err := s.Plans.LeaseState(ctx, dp.EnvironmentID); err != nil || !sameGrant(v.State, st) {
					msg.Lease = nil
					if !heldSince.IsZero() && time.Since(heldSince) < s.maxHold() && live.plan.leased && live.plan.confirmed {
						kept = true
						return false
					}
				}
			}
			if same && msg.Lease == nil {
				return false
			}
			live.plan = planStream{sent: v.State, leased: msg.Lease != nil}
			return true
		})
		if err != nil {
			return err
		}
		if kept {
			return nil
		}
		if msg.Lease != nil {
			release("converged")
		} else {
			release("sent without a lease")
		}
		if !same || msg.Lease != nil {
			sentPlan, sentHash, sentAny, leased = v.State, digest, true, msg.Lease != nil
			sentProtection = v.Protection
			if !tick {
				renew.Reset(s.renewEvery(sentPlan.WindowSeconds))
			}
		}
		return nil
	}

	if plans {
		if err := sendPlans(false); err != nil {
			return err
		}
	} else if err := send(snap); err != nil {
		return err
	}
	sent := snap.Revision
	// While the stream lives, contact is recorded every Heartbeat: the
	// console tells connected data planes from the others by it.
	beat := time.NewTicker(s.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-beat.C:
			if plans {
				sent = sentPlan.ConfigRevision
			}
			if err := s.dps.Seen(ctx, dp.ID, contact(sent)); err != nil {
				s.logger.Warn("recording data plane contact", zap.String("name", dp.Name), zap.Error(err))
			}
		case <-ctx.Done():
			s.logger.Info("data plane disconnected", zap.String("name", dp.Name),
				zap.String("environment", dp.EnvironmentSlug))
			return nil
		case <-sub.Kicked():
			return status.Errorf(codes.PermissionDenied, "certificate of %s revoked", dp.Name)
		case <-live.gone:
			return status.Error(codes.Unavailable, "stream no longer recorded: open a new one")
		case <-sub.Plans():
			if plans {
				if err := sendPlans(false); err != nil {
					return err
				}
			}
		case <-hold.C:
			if err := sendPlans(false); err != nil {
				return err
			}
		case <-renew.C:
			if err := sendPlans(true); err != nil {
				return err
			}
			// A full send during the tick may have changed the window.
			renew.Reset(s.renewEvery(sentPlan.WindowSeconds))
		case snap := <-sub.Updates():
			if plans {
				if err := sendPlans(false); err != nil {
					return err
				}
				continue
			}
			if snap.Revision <= sent {
				continue
			}
			if err := send(snap); err != nil {
				return err
			}
			sent = snap.Revision
		}
	}
}

// maxApplyError is the most of a refusal's reason kept: the console shows
// it, and a data plane's error must not fill the registry.
const maxApplyError = 2048

// maxApplyErrors: the lines of a report's errors kept, each cut as an error.
const maxApplyErrors = 50

// clipped is s cut to at most n bytes, on a character boundary.
func clipped(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

func applyErrors(in []string) []string {
	out := []string{}
	for _, e := range in {
		if len(out) == maxApplyErrors {
			break
		}
		if len(e) > maxApplyError {
			e = strings.ToValidUTF8(e[:maxApplyError], "") + "…"
		}
		out = append(out, e)
	}
	return out
}

// A health report keeps this many checkers, and nodes each; a host or owner
// is cut at maxHealthField bytes.
const (
	maxHealthCheckers = 1000
	maxHealthField    = 255
)

var healthStatuses = map[string]bool{"healthy": true, "unhealthy": true, "mostly_healthy": true, "mostly_unhealthy": true}

// ReportHealth takes the health of the upstream nodes a data plane checks,
// in place of its last report. It comes on a connection of its own, so,
// unlike Report, any of the data plane's connections counts.
func (s *Server) ReportHealth(ctx context.Context, req *pb.HealthReport) (*pb.ApplyAck, error) {
	dp, _, err := s.dataPlane(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.dps.RecordHealth(ctx, dp.ID, healthCheckers(req.Checkers)); err != nil {
		s.logger.Warn("recording a data plane's upstream health", zap.String("name", dp.Name), zap.Error(err))
		return nil, status.Error(codes.Unavailable, "data plane registry unavailable")
	}
	return &pb.ApplyAck{}, nil
}

func healthCheckers(in []*pb.HealthChecker) []repository.HealthChecker {
	out := make([]repository.HealthChecker, 0, min(len(in), maxHealthCheckers))
	for _, c := range in[:min(len(in), maxHealthCheckers)] {
		hc := repository.HealthChecker{Owner: clipped(c.Owner, maxHealthField), Type: clipped(c.Type, 16),
			Nodes: make([]repository.HealthNode, 0, min(len(c.Nodes), maxHealthCheckers))}
		for _, n := range c.Nodes[:min(len(c.Nodes), maxHealthCheckers)] {
			st := n.Status
			if !healthStatuses[st] {
				st = "unhealthy"
			}
			hc.Nodes = append(hc.Nodes, repository.HealthNode{Host: clipped(n.Host, maxHealthField),
				Port: int(min(n.Port, 65535)), Status: st, Success: int(min(n.Success, 255)),
				HTTPFailure: int(min(n.HttpFailure, 255)), TCPFailure: int(min(n.TcpFailure, 255)),
				TimeoutFailure: int(min(n.TimeoutFailure, 255))})
		}
		out = append(out, hc)
	}
	return out
}

// Report records what the data plane serves: the console tells the
// revision applied from the revision sent by it. A report names its
// stream, an open one of this instance and of the caller; one that names
// none is taken on the caller's only stream from its address, and confirms
// nothing.
func (s *Server) Report(ctx context.Context, req *pb.ApplyReport) (*pb.ApplyAck, error) {
	dp, addr, err := s.dataPlane(ctx)
	if err != nil {
		return nil, err
	}
	notTaken := status.Error(codes.FailedPrecondition, "not the data plane's current stream")
	var live *liveStream
	if req.Stream != "" {
		id, err := uuid.Parse(req.Stream)
		if err != nil {
			return nil, notTaken
		}
		live = s.presence.lookup(id)
		if live == nil || live.dp != dp.ID || live.env != dp.EnvironmentID {
			return nil, notTaken
		}
	} else {
		from := s.presence.from(dp.ID, addr)
		if len(from) != 1 {
			return nil, notTaken
		}
		live = from[0]
	}
	wait := time.NewTimer(s.ReportWait)
	defer wait.Stop()
	select {
	case live.turn <- struct{}{}:
	case <-wait.C:
		return nil, status.Error(codes.Unavailable, "the stream's last send is still being recorded")
	case <-live.gone:
		return nil, notTaken
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	defer func() { <-live.turn }()
	// The turn and gone can both be ready when a send fails.
	select {
	case <-live.gone:
		return nil, notTaken
	default:
	}
	if !live.recorded {
		return nil, status.Error(codes.Unavailable, "the stream's first send is not recorded yet")
	}
	// Even a refusal we fail to persist must withdraw the old ACK.
	// A positive report counts only once the registry accepted it.
	live.plan.confirmed = false
	if req.Serving > math.MaxInt64 || req.Refused > math.MaxInt64 {
		return nil, status.Error(codes.InvalidArgument, "revision out of range")
	}
	why := req.Error
	if len(why) > maxApplyError {
		why = strings.ToValidUTF8(why[:maxApplyError], "") + "…"
	}
	a := repository.Applied{Serving: int64(req.Serving), Refused: int64(req.Refused), Error: why,
		Errors: applyErrors(req.Errors)}
	if g := req.Geoip; g != nil {
		a.Geoip = repository.GeoipInUse{Type: clipped(g.DatabaseType, 128), BuildEpoch: int64(min(g.BuildEpoch, 1<<62)),
			SHA256: clipped(g.Sha256, 64)}
	}
	// What an adhered API's activation reads: the lease this stream
	// confirms serving, if any.
	var lease int64
	if live.plan.accepts(req) {
		lease = int64(req.Serving)
	}
	current, err := s.streams.Report(ctx, repository.StreamReport{Stream: live.id, DataPlane: dp.ID,
		Environment: dp.EnvironmentID, Instance: live.instance, Addr: addr, WithID: req.Stream != "", Applied: a,
		Lease: lease})
	if errors.Is(err, repository.ErrUnsentRevision) {
		return nil, status.Error(codes.FailedPrecondition, "revision not sent on this stream")
	}
	if errors.Is(err, repository.ErrStreamGone) {
		return nil, notTaken
	}
	if err != nil {
		s.logger.Warn("recording what a data plane serves", zap.String("name", dp.Name), zap.Error(err))
		return nil, status.Error(codes.Unavailable, "data plane registry unavailable")
	}
	live.plan.confirmed = live.plan.accepts(req)
	if req.Stream == "" && !current {
		// Not from the current stream's connection: what it says is past,
		// and it must not take it as told.
		s.logger.Debug("report off the current stream refused", zap.String("name", dp.Name), zap.String("addr", addr))
		return nil, notTaken
	}
	return &pb.ApplyAck{}, nil
}
