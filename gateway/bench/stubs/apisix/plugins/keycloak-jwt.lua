-- Bench only: lets the Admin API store keycloak-jwt routes and credentials,
-- which only fuseone-gw runs (conformance.py's keycloak_jwt_check asks
-- fuseone-gw alone). On APISIX it does nothing.
return {
    version = 0.1,
    priority = 2505,
    type = "auth",
    name = "keycloak-jwt",
    schema = {type = "object"},
    consumer_schema = {type = "object", properties = {client_id = {type = "string"}},
                       required = {"client_id"}},
    check_schema = function() return true end,
    rewrite = function() end,
}
