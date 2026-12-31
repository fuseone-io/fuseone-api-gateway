// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/fuseone/api-gateway/internal/repository"
)

// CapabilityServiceBinding is what a data plane tells, in its WatchRequest,
// when it serves a consumer carrying the _fuseone_service label on that
// service's routes alone.
const CapabilityServiceBinding = "consumer-service-binding"

// The consumer labels of a binding: the service a consumer is served on
// alone, and the developer portal subscription that manages it.
const (
	serviceLabel      = "_fuseone_service"
	subscriptionLabel = "_fuseone_subscription"
)

// Snapshot is an environment's configuration as the hub hands it out, with
// the forms the data planes get, made once per snapshot when first asked
// for. Copies share them.
type Snapshot struct {
	repository.ConfigSnapshot
	forms *forms
}

type forms struct {
	once sync.Once
	// enforcing: for data planes that enforce the binding; legacy: for the
	// others, without any bound consumer.
	enforcing, legacy json.RawMessage
	// withheld: the bound consumers left out of legacy; inconsistent: the
	// consumers left out of both, their binding not a service.
	withheld, inconsistent int
	err                    error
	warned                 sync.Once
}

func newSnapshot(s repository.ConfigSnapshot) Snapshot {
	return Snapshot{ConfigSnapshot: s, forms: &forms{}}
}

// Config is the configuration a stream gets: with bindings (it enforces
// them), every consumer whose binding names a service; without, none
// carrying the label. Neither gets a consumer whose binding names no
// service. A configuration that cannot be read reaches neither.
func (s Snapshot) Config(bindings bool) (json.RawMessage, error) {
	f := s.forms
	if f == nil {
		f = &forms{}
	}
	f.once.Do(func() { f.make(s.JSON) })
	if f.err != nil {
		return nil, f.err
	}
	if bindings {
		return f.enforcing, nil
	}
	return f.legacy, nil
}

// Withheld tells the consumers left out of the form for data planes that
// do not enforce the binding, and those left out of both. Only after
// Config.
func (s Snapshot) Withheld() (withheld, inconsistent int) {
	if s.forms == nil {
		return 0, 0
	}
	return s.forms.withheld, s.forms.inconsistent
}

// warnOnce runs fn once per snapshot, whatever the number of streams.
func (s Snapshot) warnOnce(fn func()) {
	if s.forms != nil {
		s.forms.warned.Do(fn)
	}
}

// errUnreadable: what the filter cannot read is sent to no data plane.
var errUnreadable = errors.New("the configuration cannot be read for the data planes")

// Only fixed diagnostics go to the log. Keys of the input object and
// details from the JSON decoder can contain private data.
func unreadable(reason string) error {
	return fmt.Errorf("%w: %s", errUnreadable, reason)
}

type kind int

const (
	plain kind = iota
	bound
	inconsistent
)

// make builds both forms of js. The consumers list is the only part
// rewritten: everything else, its other elements included, is kept byte
// for byte; a configuration without bound consumers is kept whole.
func (f *forms) make(js json.RawMessage) {
	start, end, consumers, err := consumersOf(js)
	if err != nil {
		f.err = err
		return
	}
	var kinds []kind
	for _, c := range consumers {
		k, err := kindOf(c)
		if err != nil {
			f.err = err
			return
		}
		switch k {
		case bound:
			f.withheld++
		case inconsistent:
			f.inconsistent++
		}
		kinds = append(kinds, k)
	}
	keep := func(wanted ...kind) json.RawMessage {
		var list bytes.Buffer
		list.WriteByte('[')
		n := 0
		for i, c := range consumers {
			ok := false
			for _, w := range wanted {
				ok = ok || kinds[i] == w
			}
			if !ok {
				continue
			}
			if n > 0 {
				list.WriteByte(',')
			}
			list.Write(c)
			n++
		}
		list.WriteByte(']')
		out := make([]byte, 0, start+list.Len()+len(js)-end)
		out = append(out, js[:start]...)
		out = append(out, list.Bytes()...)
		return append(out, js[end:]...)
	}
	f.enforcing = js
	if f.inconsistent > 0 {
		f.enforcing = keep(plain, bound)
	}
	f.legacy = f.enforcing
	if f.withheld > 0 {
		f.legacy = keep(plain)
	}
}

// consumersOf finds the consumers list of js, a JSON object: where its
// value starts and ends, and its elements as written. An omitted list
// defaults to empty in the gateway. An explicit null is invalid.
func consumersOf(js json.RawMessage) (start, end int, consumers []json.RawMessage, err error) {
	dec := json.NewDecoder(bytes.NewReader(js))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return 0, 0, nil, unreadable("not an object")
	}
	found := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return 0, 0, nil, unreadable("invalid field")
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return 0, 0, nil, unreadable("invalid field value")
		}
		if key != "consumers" {
			continue
		}
		if found {
			return 0, 0, nil, unreadable("consumers given twice")
		}
		found = true
		end = int(dec.InputOffset())
		start = end - len(value)
		if consumers, err = elementsOf(value); err != nil {
			return 0, 0, nil, err
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return 0, 0, nil, unreadable("the object does not end")
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, 0, nil, unreadable("more after the object")
	}
	return start, end, consumers, nil
}

func elementsOf(list json.RawMessage) ([]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(list))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, unreadable("consumers is not a list")
	}
	var out []json.RawMessage
	for dec.More() {
		var c json.RawMessage
		if err := dec.Decode(&c); err != nil {
			return nil, unreadable("invalid consumer")
		}
		out = append(out, c)
	}
	return out, nil
}

// kindOf classifies a consumer by its labels: bound when they name its
// service, inconsistent when they carry a binding that names none. A key
// given twice is refused: decoders do not agree on which one counts.
func kindOf(c json.RawMessage) (kind, error) {
	fields, err := objectFields(c)
	if err != nil {
		return 0, unreadable("invalid consumer")
	}
	raw, ok := fields["labels"]
	if !ok {
		return plain, nil
	}
	labels, err := objectFields(raw)
	if err != nil {
		return 0, unreadable("invalid or duplicate consumer labels")
	}
	svc, hasService := labels[serviceLabel]
	_, hasSubscription := labels[subscriptionLabel]
	if hasService || hasSubscription {
		var name string
		if !hasService || json.Unmarshal(svc, &name) != nil || strings.TrimSpace(name) == "" {
			return inconsistent, nil
		}
	}
	// objectFields returns complete JSON values without leading space.
	// The gateway deserializes labels as a map of strings.
	for _, value := range labels {
		if len(value) == 0 || value[0] != '"' {
			return 0, unreadable("non-string consumer label")
		}
	}
	if hasService {
		return bound, nil
	}
	return plain, nil
}

// objectFields reads a JSON object's fields as written.
func objectFields(js json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(js))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		if _, dup := fields[key]; dup {
			return nil, errors.New("duplicate field")
		}
		fields[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return fields, nil
}
