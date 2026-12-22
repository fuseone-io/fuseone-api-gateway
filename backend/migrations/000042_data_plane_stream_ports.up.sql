-- The ports a data plane may open for stream routes (its --stream-ports),
-- so that the console can warn of stream routes on other ports.
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS stream_ports TEXT NOT NULL DEFAULT '';
