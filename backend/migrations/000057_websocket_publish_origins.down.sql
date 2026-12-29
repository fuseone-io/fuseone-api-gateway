-- Older Event Gateways let every WebSocket session publish and accept any
-- origin. The lists of allowed origins are lost.
ALTER TABLE event_apis
    DROP COLUMN IF EXISTS websocket_allowed_origins,
    DROP COLUMN IF EXISTS websocket_publish;
