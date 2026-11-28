-- Add durable webhook source proof and fault injection state to schema version 1 databases.
BEGIN IMMEDIATE;

ALTER TABLE deployments ADD COLUMN source_repository TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN source_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN fault_mode TEXT NOT NULL DEFAULT 'none'
    CHECK (fault_mode IN ('none','probe_fail','slow','error_5xx','oom'));

PRAGMA user_version=2;
COMMIT;
