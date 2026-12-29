-- The Event Gateway reloads the Event APIs of a connection that was
-- edited or deleted. A new connection has no Event APIs yet.
CREATE OR REPLACE FUNCTION notify_kafka_connection_change() RETURNS trigger AS $$
BEGIN
    PERFORM pg_notify('kafka_connection_changed', OLD.id::text);
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS kafka_connection_update_trigger ON kafka_connections;
CREATE TRIGGER kafka_connection_update_trigger
    AFTER UPDATE ON kafka_connections
    FOR EACH ROW
    WHEN (OLD.* IS DISTINCT FROM NEW.*)
    EXECUTE FUNCTION notify_kafka_connection_change();

DROP TRIGGER IF EXISTS kafka_connection_delete_trigger ON kafka_connections;
CREATE TRIGGER kafka_connection_delete_trigger
    AFTER DELETE ON kafka_connections
    FOR EACH ROW
    EXECUTE FUNCTION notify_kafka_connection_change();
