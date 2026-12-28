DROP TABLE gw.source_usage;
ALTER TABLE authz.sources DROP COLUMN max_concurrent, DROP COLUMN timeout_s, DROP COLUMN daily_queries;
