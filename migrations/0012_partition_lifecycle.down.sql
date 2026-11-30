DROP FUNCTION IF EXISTS audit.drop_detached(interval);
DROP FUNCTION IF EXISTS audit.detach_partition(text, date, interval);
DROP TABLE IF EXISTS audit.partition_lifecycle;
