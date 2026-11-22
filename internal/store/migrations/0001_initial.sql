-- Apply on a connection with foreign_keys=ON, WAL, synchronous=NORMAL and
-- busy_timeout>=5000. The adapter validates sqlite_version()>=3.51.3 first.
-- Times are UTC Unix milliseconds; no wall-clock string ordering or NULL zeros.
-- Migration version uses PRAGMA user_version, not a fifth business table.
BEGIN IMMEDIATE;

CREATE TABLE services (
    name TEXT PRIMARY KEY NOT NULL,
    active_slot TEXT CHECK (active_slot IN ('blue','green')),
    stable_version TEXT,
    stable_image_tag TEXT,
    stable_image_sha256 TEXT,
    last_rollback_at INTEGER CHECK (last_rollback_at >= 0),
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    circuit_state TEXT NOT NULL DEFAULT 'CLOSED' CHECK (circuit_state IN ('CLOSED','OPEN')),
    circuit_opened_at INTEGER CHECK (circuit_opened_at >= 0),
    updated_at INTEGER NOT NULL CHECK (updated_at >= 0),
    stable_deploy_id TEXT,
    CHECK ((circuit_state='OPEN' AND circuit_opened_at IS NOT NULL) OR
           (circuit_state='CLOSED' AND circuit_opened_at IS NULL)),
    CHECK ((stable_deploy_id IS NULL AND stable_version IS NULL AND stable_image_tag IS NULL AND stable_image_sha256 IS NULL) OR
           (stable_deploy_id IS NOT NULL AND stable_version IS NOT NULL AND stable_image_tag IS NOT NULL AND stable_image_sha256 IS NOT NULL)),
    CHECK (stable_image_sha256 IS NULL OR (length(stable_image_sha256)=71 AND substr(stable_image_sha256,1,7)='sha256:' AND substr(stable_image_sha256,8) NOT GLOB '*[^0-9a-f]*')),
    FOREIGN KEY (name,stable_deploy_id) REFERENCES deployments(service_name,id) DEFERRABLE INITIALLY DEFERRED
) STRICT;

CREATE TABLE deployments (
    id TEXT PRIMARY KEY NOT NULL,
    service_name TEXT NOT NULL REFERENCES services(name),
    trigger_type TEXT NOT NULL CHECK (trigger_type IN ('cli','webhook','auto_rollback','manual_rollback')),
    version TEXT NOT NULL,
    image_tag TEXT,
    image_sha256 TEXT CHECK (image_sha256 IS NULL OR (length(image_sha256)=71 AND substr(image_sha256,1,7)='sha256:' AND substr(image_sha256,8) NOT GLOB '*[^0-9a-f]*')),
    target_slot TEXT NOT NULL CHECK (target_slot IN ('blue','green')),
    status TEXT NOT NULL CHECK (status IN ('PENDING','BUILDING','PRECHECKING','SWITCHING','OBSERVING','SUCCEEDED','FAILED')),
    error_reason TEXT,
    rollback_of TEXT,
    created_at INTEGER NOT NULL CHECK (created_at >= 0),
    updated_at INTEGER NOT NULL CHECK (updated_at >= created_at),
    finished_at INTEGER CHECK (finished_at >= created_at),
    switched_at INTEGER CHECK (switched_at >= created_at),
    observation_deadline INTEGER,
    container_id TEXT,
    UNIQUE (service_name,id),
    FOREIGN KEY (service_name,rollback_of) REFERENCES deployments(service_name,id),
    CHECK (rollback_of IS NULL OR rollback_of != id),
    CHECK ((trigger_type IN ('auto_rollback','manual_rollback') AND rollback_of IS NOT NULL) OR
           (trigger_type IN ('cli','webhook') AND rollback_of IS NULL)),
    CHECK ((status IN ('SUCCEEDED','FAILED') AND finished_at IS NOT NULL) OR
           (status NOT IN ('SUCCEEDED','FAILED') AND finished_at IS NULL)),
    CHECK ((switched_at IS NULL AND observation_deadline IS NULL) OR
           (switched_at IS NOT NULL AND observation_deadline IS NOT NULL AND observation_deadline > switched_at) OR
           (status='FAILED' AND error_reason IS NOT NULL AND error_reason='drain_timeout_in_flight' AND switched_at IS NOT NULL AND observation_deadline IS NULL)),
    CHECK (status NOT IN ('OBSERVING','SUCCEEDED') OR
           (switched_at IS NOT NULL AND container_id IS NOT NULL AND image_tag IS NOT NULL AND image_sha256 IS NOT NULL))
) STRICT;

CREATE TABLE service_locks (
    service_name TEXT PRIMARY KEY NOT NULL REFERENCES services(name),
    deploy_id TEXT NOT NULL UNIQUE,
    holder_pid INTEGER NOT NULL CHECK (holder_pid > 0),
    holder_instance_id TEXT NOT NULL CHECK (length(holder_instance_id)>0),
    acquired_at INTEGER NOT NULL CHECK (acquired_at >= 0),
    expires_at INTEGER NOT NULL CHECK (expires_at > acquired_at),
    FOREIGN KEY (service_name,deploy_id) REFERENCES deployments(service_name,id)
) STRICT;

CREATE TABLE incident_reports (
    id TEXT PRIMARY KEY NOT NULL,
    service_name TEXT NOT NULL REFERENCES services(name),
    deploy_id TEXT NOT NULL,
    trigger_source TEXT NOT NULL CHECK (trigger_source IN ('alertmanager','docker_oom','docker_die')),
    summary TEXT NOT NULL,
    report_path TEXT NOT NULL CHECK (report_path GLOB 'reports/*' AND report_path NOT LIKE '%..%' AND
        report_path NOT LIKE '%.json' AND report_path NOT LIKE '%.md' AND instr(report_path,char(92))=0),
    dedup_key TEXT NOT NULL UNIQUE CHECK (length(dedup_key)>0),
    created_at INTEGER NOT NULL CHECK (created_at >= 0),
    FOREIGN KEY (service_name,deploy_id) REFERENCES deployments(service_name,id)
) STRICT;

CREATE INDEX deployments_service_history ON deployments(service_name,created_at DESC,id DESC);
CREATE INDEX deployments_webhook_window ON deployments(service_name,version,created_at DESC) WHERE trigger_type='webhook';
CREATE UNIQUE INDEX deployments_one_auto_rollback ON deployments(rollback_of) WHERE trigger_type='auto_rollback';
CREATE INDEX incident_reports_deployment ON incident_reports(deploy_id,created_at DESC,id DESC);

CREATE TRIGGER deployment_transition_guard BEFORE UPDATE OF status ON deployments
WHEN NOT (
    (OLD.status='PENDING' AND NEW.status IN ('BUILDING','FAILED')) OR
    (OLD.status='BUILDING' AND NEW.status IN ('PRECHECKING','FAILED')) OR
    (OLD.status='PRECHECKING' AND NEW.status IN ('SWITCHING','FAILED')) OR
    (OLD.status='SWITCHING' AND NEW.status IN ('OBSERVING','FAILED')) OR
    (OLD.status='OBSERVING' AND NEW.status IN ('SUCCEEDED','FAILED'))
)
BEGIN SELECT RAISE(ABORT,'invalid_transition'); END;

CREATE TRIGGER deployment_terminal_immutable BEFORE UPDATE ON deployments
WHEN OLD.status IN ('SUCCEEDED','FAILED')
BEGIN SELECT RAISE(ABORT,'terminal_deployment_immutable'); END;

PRAGMA user_version=1;
COMMIT;
