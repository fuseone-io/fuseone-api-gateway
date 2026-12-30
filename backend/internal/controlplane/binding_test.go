// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
)

func snapshotOf(js string) Snapshot {
	return newSnapshot(repository.ConfigSnapshot{Revision: 7, JSON: json.RawMessage(js)})
}

func config(t *testing.T, s Snapshot, bindings bool) string {
	t.Helper()
	got, err := s.Config(bindings)
	if err != nil {
		t.Fatalf("bindings=%v: %v", bindings, err)
	}
	return string(got)
}

// A data plane that does not enforce service bindings gets no consumer
// carrying the label, whatever its name, origin or value. One that does
// gets them all, except those whose binding is not a service: neither
// gets a credential without its binding.
func TestBoundConsumersReachOnlyDataPlanesThatEnforceTheBinding(t *testing.T) {
	const (
		plain    = `{"username":"app","plugins":{"key-auth":{"key":"k-app"}},"labels":{"team":"ops"}}`
		nolabels = `{"username":"bare","plugins":{"key-auth":{"key":"k-bare"}}}`
		portal   = `{"username":"dev-1","group_id":"gold","labels":{"_fuseone_service":"svc-a","_fuseone_subscription":"1"},"plugins":{"key-auth":{"key":"fo_1"}}}`
		manual   = `{"username":"partner","labels":{"_fuseone_service":"svc-b"},"plugins":{"key-auth":{"key":"k-partner"}}}`
		empty    = `{"username":"empty","labels":{"_fuseone_service":""},"plugins":{"key-auth":{"key":"k-empty"}}}`
		number   = `{"username":"number","labels":{"_fuseone_service":12},"plugins":{"key-auth":{"key":"k-number"}}}`
		orphan   = `{"username":"dev-2","labels":{"_fuseone_subscription":"2"},"plugins":{"key-auth":{"key":"fo_2"}}}`
		nullSvc  = `{"username":"dev-3","labels":{"_fuseone_service":null,"_fuseone_subscription":"3"},"plugins":{"key-auth":{"key":"fo_3"}}}`
	)
	all := `{"routes":[{"id":"r1","service_id":"svc-a"}],"consumers":[` +
		plain + `,` + portal + `,` + nolabels + `,` + manual + `,` + empty + `,` + number + `,` + orphan + `,` + nullSvc +
		`],"consumer_groups":[{"id":"gold"}]}`
	s := snapshotOf(all)
	legacy := `{"routes":[{"id":"r1","service_id":"svc-a"}],"consumers":[` + plain + `,` + nolabels +
		`],"consumer_groups":[{"id":"gold"}]}`
	if got := config(t, s, false); got != legacy {
		t.Fatalf("without the capability:\n got %s\nwant %s", got, legacy)
	}
	full := `{"routes":[{"id":"r1","service_id":"svc-a"}],"consumers":[` + plain + `,` + portal + `,` + nolabels + `,` + manual +
		`],"consumer_groups":[{"id":"gold"}]}`
	if got := config(t, s, true); got != full {
		t.Fatalf("with the capability:\n got %s\nwant %s", got, full)
	}
	if string(s.JSON) != all {
		t.Fatalf("the snapshot changed: %s", s.JSON)
	}
}

// What the filter leaves is sent as it was: numbers, unknown fields, the
// order of the keys and empty lists. A snapshot without bound consumers is
// sent byte for byte, to every data plane.
func TestTheFilterKeepsTheRestAsWritten(t *testing.T) {
	const kept = `{"z_unknown":{"b":1,"a":[]},"routes":[],"consumers":[{"username":"app","plugins":{"limit-count":{"count":12345678901234567890,"time_window":1.50,"x":1e400}}}],` +
		"\n  " + `"plugin_metadata":[],"a_last":null}`
	for _, js := range []string{kept, `{}`, `{"consumers":[]}`, `{"routes":[{"id":"r"}]}`} {
		s := snapshotOf(js)
		for _, bindings := range []bool{false, true} {
			got, err := s.Config(bindings)
			if err != nil || !bytes.Equal(got, []byte(js)) {
				t.Fatalf("bindings=%v %s: %s %v", bindings, js, got, err)
			}
		}
	}
	s := snapshotOf(`{"b":2, "consumers" : [ {"username":"dev","labels":{"_fuseone_service":"s"}} ] ,"a":1.0}`)
	if got := config(t, s, false); got != `{"b":2, "consumers" : [] ,"a":1.0}` {
		t.Fatalf("filtered: %s", got)
	}
}

// A configuration the filter cannot read is sent to no data plane: never
// the original as a fallback.
func TestAConfigurationTheFilterCannotReadIsNotSent(t *testing.T) {
	for _, js := range []string{
		``,
		`not json`,
		`[]`,
		`{"consumers":{}}`,
		`{"consumers":["dev-1"]}`,
		`{"consumers":[{"username":"dev-1","labels":"_fuseone_service"}]}`,
		`{"consumers":[{"username":"dev-1","labels":["_fuseone_service"]}]}`,
		`{"consumers":[{"username":"app"}],"consumers":[{"username":"dev-1","labels":{"_fuseone_service":"s"}}]}`,
		`{"consumers":[{"username":"dev-1","labels":{"_fuseone_service":"s"}}]`,
		`{"consumers":[{"username":"dev-1","labels":{"_fuseone_service":"s"}}]} trailing`,
		`{"consumers":[{"username":"dev-1","labels":{"_fuseone_service":"s"},"labels":{}}]}`,
		`{"consumers":[{"username":"dev-1","labels":{"_fuseone_service":"s","_fuseone_service":""}}]}`,
	} {
		s := snapshotOf(js)
		for _, bindings := range []bool{false, true} {
			if got, err := s.Config(bindings); err == nil {
				t.Errorf("bindings=%v %q: sent %s", bindings, js, got)
			}
		}
	}
}

// The forms are made once per snapshot, whatever the number of streams
// asking at once, and every copy of the snapshot shares them.
func TestTheFormsAreSharedByEveryCopyOfASnapshot(t *testing.T) {
	s := snapshotOf(`{"consumers":[{"username":"app"},{"username":"dev","labels":{"_fuseone_service":"s"}}]}`)
	var wg sync.WaitGroup
	results := make([]string, 64)
	for i := range results {
		wg.Add(1)
		copy := s
		go func() {
			defer wg.Done()
			got, err := copy.Config(i%2 == 1)
			if err != nil {
				t.Error(err)
			}
			results[i] = string(got)
		}()
	}
	wg.Wait()
	for i, got := range results {
		want := `{"consumers":[{"username":"app"}]}`
		if i%2 == 1 {
			want = `{"consumers":[{"username":"app"},{"username":"dev","labels":{"_fuseone_service":"s"}}]}`
		}
		if got != want {
			t.Fatalf("%d: %s", i, got)
		}
	}
	first, _ := s.Config(false)
	again, _ := s.Config(false)
	if &first[0] != &again[0] {
		t.Fatal("the form was made twice")
	}
}

// The gateway reads a vector of consumers and a map of string labels. A
// missing field gets a default; an explicit null does not.
func TestTheFilterRefusesUnreadableConsumerListsAndLabels(t *testing.T) {
	for _, js := range []string{
		`{"consumers":null}`,
		`{"consumers":[{"username":"app","labels":null}]}`,
		`{"consumers":[{"username":"app","labels":{"team":42}}]}`,
		`{"consumers":[{"username":"app","labels":{"team":null}}]}`,
		`{"consumers":[{"username":"app","labels":{"_fuseone_service":"svc","_fuseone_subscription":false}}]}`,
	} {
		s := snapshotOf(js)
		for _, bindings := range []bool{true, false} {
			if got, err := s.Config(bindings); err == nil || got != nil {
				t.Errorf("bindings=%v: accepted %s", bindings, js)
			}
		}
	}
}

func TestAWhitespaceOnlyBindingIsNotAService(t *testing.T) {
	s := snapshotOf(`{"consumers":[{"username":"app"},{"username":"partner","labels":{"_fuseone_service":" \t "}}]}`)
	for _, bindings := range []bool{true, false} {
		if got := config(t, s, bindings); got != `{"consumers":[{"username":"app"}]}` {
			t.Errorf("bindings=%v: got %s", bindings, got)
		}
	}
}

func TestFilterErrorsDoNotQuoteInputFields(t *testing.T) {
	for _, js := range []string{
		`{"consumers":[{"labels":{"sample-private-label":"a","sample-private-label":"b"}}]}`,
		`{"sample-private-label": [}`,
	} {
		_, err := snapshotOf(js).Config(false)
		if err == nil || strings.Contains(err.Error(), "sample-private-label") {
			t.Errorf("expected a diagnostic without input fields, got %v", err)
		}
	}
}
