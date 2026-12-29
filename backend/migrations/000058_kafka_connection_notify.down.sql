DROP TRIGGER IF EXISTS kafka_connection_delete_trigger ON kafka_connections;
DROP TRIGGER IF EXISTS kafka_connection_update_trigger ON kafka_connections;
DROP FUNCTION IF EXISTS notify_kafka_connection_change();
