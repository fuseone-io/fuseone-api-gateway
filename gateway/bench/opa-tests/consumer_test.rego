# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

package bench_test

import data.bench

# Compare the shared identity. Consumer plugin configuration is private to
# each gateway. The Rust OPA tests check its omission from the input.
test_echo_compares_the_shared_identity if {
	common := {"username": "confann", "consumer_name": "confann"}
	full := object.union(common, {"plugins": {"key-auth": {}, "basic-auth": {}, "jwt-auth": {}, "hmac-auth": {}}})
	left := bench.consumer with input as {"consumer": full}
	right := bench.consumer with input as {"consumer": common}
	left == right
	right.username == "confann"
	right.consumer_name == "confann"
	other := bench.consumer with input as {"consumer": {"username": "confbob", "consumer_name": "confbob"}}
	other != right
}

test_echo_keeps_the_absent_consumer_distinct if {
	missing := bench.consumer with input as {}
	missing == null
}
