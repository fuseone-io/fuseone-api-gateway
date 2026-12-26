# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Policies the conformance asks through both gateways' opa plugin.
package bench

# What a gateway sent, minus what differs between two gateways by nature: the
# Host header (each has its port), the gateway's own address, the client's
# port and the time. Of those, only the types are compared.
seen := {
	"type": input.type,
	# host and x-forwarded-host/port carry the port each gateway is published on.
	"request": object.union(object.remove(input.request, ["headers"]), {"headers": object.union(
		object.remove(input.request.headers, ["host"]),
		{h: "<published>" | some h in ["x-forwarded-host", "x-forwarded-port"]; input.request.headers[h]},
	)}),
	"var": {
		"remote_addr": input.var.remote_addr,
		"server_port": input.var.server_port,
		"types": [type_name(input.var.server_addr), type_name(input.var.remote_port), type_name(input.var.timestamp)],
	},
	# The gw sends the route as written; APISIX its merged internal copy.
	"route": object.filter(object.get(input, "route", {}), ["id", "name", "labels", "service_id", "upstream_id"]),
	"service": object.get(input, "service", null),
	"consumer": consumer,
}

# Compare shared identity fields. fuseone-gw sends consumer metadata only.
# Its Rust tests assert the exact set of fields sent to the policy.
consumer := {
	"username": input.consumer.username,
	"consumer_name": input.consumer.consumer_name,
} if {
	input.consumer
} else := null

# Refuses with what it was sent as the reason.
echo := {"allow": false, "status_code": 418, "reason": seen}

# x-opa decides.
decide := {"allow": true, "headers": {"X-User-ID": "opa-user", "X-Roles": ["a", "b"]}} if {
	input.request.headers["x-opa"] == "allow"
} else := {
	"allow": false,
	"status_code": 401,
	"reason": "token required",
	"headers": {"WWW-Authenticate": "Bearer realm=\"opa\""},
} if {
	input.request.headers["x-opa"] == "401"
} else := {"allow": false, "reason": {"why": ["denied"], "n": 1}} if {
	input.request.headers["x-opa"] == "object"
} else := {"allow": true} if {
	input.request.headers["x-opa"] == "bare"
} else := {"allow": false}

# Not a decision: a result without allow is a refusal, a non-object one an error.
noallow := {"reason": "no allow field"}
