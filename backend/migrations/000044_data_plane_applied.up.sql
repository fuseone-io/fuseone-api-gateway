-- What each data plane reports it serves, on its current stream: the
-- revision it applied (NULL until it reports, as data planes from before
-- the report never do), and the last revision it refused, with why. A new
-- stream starts unconfirmed; reports are taken only from the connection
-- of the current stream (stream_addr), heartbeats only from that stream
-- (stream_id: one per Watch, so two streams on one connection differ).
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS stream_id TEXT NOT NULL DEFAULT '';
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS stream_addr TEXT NOT NULL DEFAULT '';
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS applied_revision BIGINT;
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS applied_at TIMESTAMPTZ;
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS refused_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS apply_error TEXT NOT NULL DEFAULT '';
