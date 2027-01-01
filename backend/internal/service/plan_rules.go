// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// PlanInvalidError is a refused plan field: a 400.
type PlanInvalidError struct {
	Field  string
	Reason string
}

func (e *PlanInvalidError) Error() string { return e.Field + ": " + e.Reason }

func invalid(field, format string, args ...any) error {
	return &PlanInvalidError{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// PlanRules are a plan's technical rules: its mandatory filter and its
// flows. Frozen, they are a revision.
type PlanRules struct {
	Filter *PlanFilter `json:"filter,omitempty"`
	Flows  []PlanFlow  `json:"flows"`
}

// PlanFilter allows or denies requests by method and path: the method and
// normalized path that selected the route, before any transformation.
// Allow refuses what no rule matches; deny refuses what a rule matches.
type PlanFilter struct {
	Mode  string           `json:"mode"`
	Rules []PlanFilterRule `json:"rules"`
}

type PlanFilterRule struct {
	ID      string   `json:"id"`
	Methods []string `json:"methods,omitempty"`
	Paths   []string `json:"paths"`
}

// PlanFlow runs its policies on the requests it matches (no methods or no
// paths: all). Every matching flow runs, in the published order; responses
// go back through the flows in reverse order, each flow's response list in
// its declared order.
type PlanFlow struct {
	ID       string       `json:"id"`
	Name     string       `json:"name,omitempty"`
	Methods  []string     `json:"methods,omitempty"`
	Paths    []string     `json:"paths,omitempty"`
	Request  []PlanPolicy `json:"request"`
	Response []PlanPolicy `json:"response"`
}

// PlanPolicy is one occurrence of a policy. Its id is stable: it owns the
// policy's counters (a quota survives a key rotation or a reordering).
type PlanPolicy struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Config map[string]any `json:"config"`
}

const (
	planRulesMaxBytes   = 256 << 10
	planMaxFilterRules  = 128
	planMaxFlows        = 64
	planMaxPolicies     = 32
	planMaxPathsPerRule = 64
)

var (
	planIDFormat   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	planSlugFormat = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$`)
	planMethods    = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
)

// The policies a plan's flows take in P1, and in which phase. Each has a
// defined composition with the API's chain: both apply.
var planPolicyPhases = map[string]string{
	"limit-count":        "request",
	"limit-req":          "request",
	"ip-restriction":     "request",
	"proxy-rewrite":      "request",
	"resource-filtering": "request",
	"response-rewrite":   "response",
}

// Authentication belongs to the plan's security; none of these may change
// the identity a plan selected.
var planAuthPolicies = []string{"key-auth", "basic-auth", "jwt-auth", "hmac-auth", "ldap-auth", "oidc-jwt",
	"wolf-rbac", "multi-auth", "jwe-decrypt", "openid-connect", "authz-keycloak", "authz-casdoor",
	"forward-auth", "opa", "client-cert", "consumer-restriction"}

// Check the input before decoding into structs: encoding/json accepts
// duplicate names and case aliases, including a later null filter.
func uniquePlanFields(d *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("plan document nested too deeply")
	}
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		names := map[string]bool{}
		for d.More() {
			tok, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := tok.(string)
			if !ok {
				return errors.New("expected an object member")
			}
			normalized := strings.ToUpper(name)
			if names[normalized] {
				return errors.New("duplicate object member")
			}
			names[normalized] = true
			if err := uniquePlanFields(d, depth+1); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := uniquePlanFields(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}

// decodeStrict reads one JSON value, refusing unknown fields and keeping
// numbers as written.
func decodeStrict(raw []byte, dst any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) {
		return errors.New("expected a JSON object")
	}
	check := json.NewDecoder(bytes.NewReader(raw))
	check.UseNumber()
	if err := uniquePlanFields(check, 0); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

// ParsePlanRules validates a draft and returns it in canonical form, with
// the SHA-256 of that form: equal rules, equal bytes.
func ParsePlanRules(raw []byte) (canonical []byte, hash string, err error) {
	if len(raw) > planRulesMaxBytes {
		return nil, "", invalid("draft", "larger than %d bytes", planRulesMaxBytes)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte(`{}`)
	}
	var r PlanRules
	if err := decodeStrict(raw, &r); err != nil {
		return nil, "", invalid("draft", "%v", err)
	}
	if err := r.validate(); err != nil {
		return nil, "", err
	}
	if r.Flows == nil {
		r.Flows = []PlanFlow{}
	}
	for i := range r.Flows {
		if r.Flows[i].Request == nil {
			r.Flows[i].Request = []PlanPolicy{}
		}
		// A plan's quota answers 429 when exceeded, unless it says
		// otherwise; written here so the frozen revision carries it.
		for j := range r.Flows[i].Request {
			p := &r.Flows[i].Request[j]
			if _, ok := p.Config["rejected_code"]; p.Name == "limit-count" && !ok {
				p.Config["rejected_code"] = json.Number("429")
			}
		}
		if r.Flows[i].Response == nil {
			r.Flows[i].Response = []PlanPolicy{}
		}
	}
	// encoding/json writes map keys sorted and json.Number as written.
	canonical, err = json.Marshal(r)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(canonical)
	return canonical, hex.EncodeToString(sum[:]), nil
}

type planIDs map[string]string

func (ids planIDs) take(field, id string) error {
	if !planIDFormat.MatchString(id) {
		return invalid(field, "id %q: lowercase letters, digits, - and _, up to 63", id)
	}
	if prev, ok := ids[id]; ok {
		return invalid(field, "id %q is already used by %s", id, prev)
	}
	ids[id] = field
	return nil
}

func (r *PlanRules) validate() error {
	ids := planIDs{}
	if r.Filter != nil {
		if err := r.Filter.validate("filter", ids); err != nil {
			return err
		}
	}
	if len(r.Flows) > planMaxFlows {
		return invalid("flows", "at most %d", planMaxFlows)
	}
	for i := range r.Flows {
		f := &r.Flows[i]
		field := fmt.Sprintf("flows[%d]", i)
		if err := ids.take(field, f.ID); err != nil {
			return err
		}
		if utf8.RuneCountInString(f.Name) > 255 {
			return invalid(field+".name", "at most 255 characters")
		}
		if err := validMethods(field+".methods", f.Methods, false); err != nil {
			return err
		}
		if err := validPaths(field+".paths", f.Paths, false); err != nil {
			return err
		}
		if len(f.Request)+len(f.Response) > planMaxPolicies {
			return invalid(field, "at most %d policies", planMaxPolicies)
		}
		for _, phase := range []struct {
			name string
			list []PlanPolicy
		}{{"request", f.Request}, {"response", f.Response}} {
			for j := range phase.list {
				if err := phase.list[j].validate(fmt.Sprintf("%s.%s[%d]", field, phase.name, j), phase.name, ids); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (f *PlanFilter) validate(field string, ids planIDs) error {
	if f.Mode != "allow" && f.Mode != "deny" {
		return invalid(field+".mode", "allow or deny")
	}
	if len(f.Rules) == 0 {
		return invalid(field+".rules", "at least one rule")
	}
	if len(f.Rules) > planMaxFilterRules {
		return invalid(field+".rules", "at most %d", planMaxFilterRules)
	}
	for i := range f.Rules {
		rf := fmt.Sprintf("%s.rules[%d]", field, i)
		if err := ids.take(rf, f.Rules[i].ID); err != nil {
			return err
		}
		if err := validMethods(rf+".methods", f.Rules[i].Methods, false); err != nil {
			return err
		}
		if err := validPaths(rf+".paths", f.Rules[i].Paths, true); err != nil {
			return err
		}
	}
	return nil
}

func validMethods(field string, methods []string, required bool) error {
	if required && len(methods) == 0 {
		return invalid(field, "at least one method")
	}
	seen := map[string]bool{}
	for _, m := range methods {
		if !slices.Contains(planMethods, m) {
			return invalid(field, "%q is not one of %s", m, strings.Join(planMethods, ", "))
		}
		if seen[m] {
			return invalid(field, "%s twice", m)
		}
		seen[m] = true
	}
	return nil
}

// validPaths takes paths as the router matches them: an exact path, or a
// prefix ending in /*. No query, fragment, dot segment or empty segment.
func validPaths(field string, paths []string, required bool) error {
	if required && len(paths) == 0 {
		return invalid(field, "at least one path")
	}
	if len(paths) > planMaxPathsPerRule {
		return invalid(field, "at most %d", planMaxPathsPerRule)
	}
	for _, p := range paths {
		if err := validPath(p); err != nil {
			return invalid(field, "%q: %v", p, err)
		}
	}
	return nil
}

func validPath(p string) error {
	if len(p) == 0 || p[0] != '/' || utf8.RuneCountInString(p) > 512 {
		return errors.New("starts with / and has at most 512 characters")
	}
	for _, c := range p {
		if c <= ' ' || c == 0x7f || c == '?' || c == '#' || c == '\\' || c == '%' {
			return errors.New("no spaces, control characters, ?, #, \\ or %")
		}
	}
	if strings.Contains(p, "//") {
		return errors.New("no empty segment")
	}
	body := p
	if strings.HasSuffix(p, "/*") {
		body = strings.TrimSuffix(p, "*")
	}
	if strings.Contains(body, "*") {
		return errors.New("* only as a last segment, /*")
	}
	if p == "/" || body == "/" {
		return nil
	}
	for _, seg := range strings.Split(strings.Trim(body, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("no empty, . or .. segments")
		}
	}
	return nil
}

func (p *PlanPolicy) validate(field, phase string, ids planIDs) error {
	if err := ids.take(field, p.ID); err != nil {
		return err
	}
	if slices.Contains(planAuthPolicies, p.Name) {
		return invalid(field+".name", "%s: authentication belongs to the plan's security", p.Name)
	}
	want, ok := planPolicyPhases[p.Name]
	if !ok {
		names := make([]string, 0, len(planPolicyPhases))
		for n := range planPolicyPhases {
			names = append(names, n)
		}
		slices.Sort(names)
		return invalid(field+".name", "%q is not a policy of plans: %s", p.Name, strings.Join(names, ", "))
	}
	if want != phase {
		return invalid(field+".name", "%s runs in the %s phase", p.Name, want)
	}
	if p.Config == nil {
		return invalid(field+".config", "an object")
	}
	switch p.Name {
	case "limit-count", "limit-req":
		// The gateway scopes counters: environment, API, plan, this policy's
		// id and the subscription (keyless: the effective client address).
		for _, k := range []string{"key", "key_type", "group", "rules"} {
			if _, ok := p.Config[k]; ok {
				return invalid(field+".config."+k, "a plan's counters are scoped by the gateway")
			}
		}
		// Per-rule keys in limit-count.rules also override the counter scope.
		if p.Name == "limit-count" {
			for _, k := range []string{"count", "time_window"} {
				n, _ := p.Config[k].(json.Number)
				v, err := strconv.ParseUint(n.String(), 10, 64)
				if err != nil || v == 0 {
					return invalid(field+".config."+k, "a positive integer")
				}
			}
			if value, ok := p.Config["rejected_code"]; ok {
				n, _ := value.(json.Number)
				code, err := strconv.ParseUint(n.String(), 10, 16)
				if err != nil || code < 200 || code > 599 {
					return invalid(field+".config.rejected_code", "an HTTP status from 200 to 599")
				}
			}
			for _, k := range []string{"redis_password", "sentinel_password"} {
				if value, ok := p.Config[k]; ok {
					ref, _ := value.(string)
					if !strings.HasPrefix(ref, "$secret://") || len(ref) <= len("$secret://") {
						return invalid(field+".config."+k, "use a secret reference")
					}
				}
			}
		} else {
			for _, k := range []string{"rate", "burst"} {
				n, _ := p.Config[k].(json.Number)
				v, err := n.Float64()
				if err != nil || v < 0 || k == "rate" && v == 0 {
					return invalid(field+".config."+k, "rate must be positive and burst non-negative")
				}
			}
			if policy, ok := p.Config["policy"]; ok && policy != "local" {
				return invalid(field+".config.policy", "limit-req is local")
			}
		}
	case "ip-restriction":
		white, w := p.Config["whitelist"]
		black, b := p.Config["blacklist"]
		if w == b {
			return invalid(field+".config", "exactly one of whitelist and blacklist")
		}
		list := white
		if b {
			list = black
		}
		entries, _ := list.([]any)
		if len(entries) == 0 {
			return invalid(field+".config", "nonempty IP list")
		}
		for _, entry := range entries {
			val, _ := entry.(string)
			if a, err := netip.ParseAddr(val); err == nil && a.Zone() == "" {
				continue
			}
			if _, err := netip.ParsePrefix(val); err != nil {
				return invalid(field+".config", "expected an IP or CIDR")
			}
		}
	case "proxy-rewrite", "response-rewrite":
		for k := range p.Config {
			if k != "headers" {
				return invalid(field+".config."+k, "a plan's %s changes headers only", p.Name)
			}
		}
		if _, ok := p.Config["headers"].(map[string]any); !ok {
			return invalid(field+".config.headers", "an object")
		}
	case "resource-filtering":
		raw, err := json.Marshal(p.Config)
		if err != nil {
			return err
		}
		var f PlanFilter
		if err := decodeStrict(raw, &f); err != nil {
			return invalid(field+".config", "%v", err)
		}
		if err := f.validate(field+".config", ids); err != nil {
			return err
		}
	}
	return nil
}

// ParsePlanFilter validates an API's own mandatory filter (null: none).
func ParsePlanFilter(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > planRulesMaxBytes {
		return nil, invalid("filter", "larger than %d bytes", planRulesMaxBytes)
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var f PlanFilter
	if err := decodeStrict(raw, &f); err != nil {
		return nil, invalid("filter", "%v", err)
	}
	if err := f.validate("filter", planIDs{}); err != nil {
		return nil, err
	}
	return json.Marshal(f)
}

// Headers a key can never come in: credentials of other schemes, hop-by-hop
// and framing headers, and those proxies and the platform set.
var planReservedHeaders = []string{"authorization", "proxy-authorization", "cookie", "set-cookie", "host",
	"content-length", "content-type", "transfer-encoding", "connection", "keep-alive", "upgrade", "te",
	"trailer", "expect", "forwarded", "via", "origin", "referer", "user-agent", "accept",
	"x-real-ip", "x-request-id", "traceparent", "tracestate"}

var planReservedPrefixes = []string{"x-forwarded-", "x-fuseone-", "cf-", "sec-", "access-control-"}

// ValidKeyHeader checks the name a key comes in. In P1 it stays apikey, the
// name the Try-It panel sends, until the panel can send another.
func ValidKeyHeader(h string) error {
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`).MatchString(h) {
		return invalid("key_header", "a lowercase header name")
	}
	if slices.Contains(planReservedHeaders, h) {
		return invalid("key_header", "%s is reserved", h)
	}
	for _, p := range planReservedPrefixes {
		if strings.HasPrefix(h, p) {
			return invalid("key_header", "%s* headers are reserved", p)
		}
	}
	if h != "apikey" {
		return invalid("key_header", "only apikey for now: the developer portal's Try-It panel sends that header")
	}
	return nil
}
