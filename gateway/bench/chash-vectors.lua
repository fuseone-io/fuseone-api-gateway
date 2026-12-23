-- Copyright 2026 FuseOne
-- SPDX-License-Identifier: Apache-2.0

-- Test vectors for src/lb/chash.rs, from resty.chash as APISIX uses it:
-- docker cp bench/chash-vectors.lua fogw-bench-apisix-1:/tmp/v.lua
-- docker exec fogw-bench-apisix-1 /usr/local/openresty/bin/resty /tmp/v.lua
package.path = "/usr/local/apisix/?.lua;/usr/local/apisix/deps/share/lua/5.1/?.lua;" .. package.path
package.cpath = "/usr/local/apisix/deps/lib/lua/5.1/?.so;/usr/local/apisix/deps/lib64/lua/5.1/?.so;" .. package.cpath
local chash = require("resty.chash")
local sets = {
  {["10.0.0.1:80"]=1, ["10.0.0.2:80"]=1, ["10.0.0.3:80"]=1},
  {["10.0.0.1:80"]=1, ["10.0.0.2:80"]=3},
  {["192.168.1.10:1883"]=2, ["192.168.1.11:1883"]=2, ["192.168.1.12:1883"]=4},
}
for s, nodes in ipairs(sets) do
  local ns, g = {}, 0
  for serv, w in pairs(nodes) do g = (g == 0) and w or (function(a,b) while b ~= 0 do a, b = b, a % b end return a end)(g, w) end
  local servers = {}
  for serv, w in pairs(nodes) do local id = serv:gsub(":", "\0"); ns[id] = w / g; servers[id] = serv end
  local p = chash:new(ns)
  local out = {}
  for i = 0, 29 do local id, idx = p:find("key" .. i); out[#out+1] = servers[id] .. "@" .. idx end
  local first, i0 = p:find("client-1"); local walk = {servers[first]}
  local idx = i0
  for k = 1, 5 do local id; id, idx = p:next(idx); walk[#walk+1] = servers[id] end
  print("set" .. s .. " " .. table.concat(out, ","))
  print("walk" .. s .. " " .. table.concat(walk, ","))
end
