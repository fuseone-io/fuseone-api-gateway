-- WebSocket sessions publish only when websocket_publish is on, and
-- browsers may open them only from the gateway's own origin and the
-- origins listed here (scheme://host[:port], normalized by the API).
ALTER TABLE event_apis
    ADD COLUMN IF NOT EXISTS websocket_publish         BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS websocket_allowed_origins TEXT[]  NOT NULL DEFAULT '{}';

-- Every WebSocket session could publish before. Keep that where REST
-- produce is on, the switch publishing now follows.
UPDATE event_apis SET websocket_publish = true
    WHERE websocket_enabled AND rest_produce AND NOT websocket_publish;
