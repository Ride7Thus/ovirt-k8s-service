-- Backups of the data of the clusters (etcd). The files are in a directory of the service.

-- +goose Up
CREATE TABLE backup (
    id                 uuid PRIMARY KEY,
    cluster_id         uuid NOT NULL REFERENCES cluster ON DELETE CASCADE,
    status             text NOT NULL,
    status_reason      text,
    reason             text NOT NULL,
    kubernetes_version text NOT NULL,
    patch              text NOT NULL,
    template_id        uuid NOT NULL,
    data_bytes         bigint,
    sha256             bytea,
    size_bytes         bigint,
    user_name          text,
    created_at         timestamptz NOT NULL,
    finished_at        timestamptz
);
CREATE INDEX backup_cluster ON backup (cluster_id, created_at);
-- one at a time
CREATE UNIQUE INDEX backup_creating ON backup (cluster_id) WHERE status = 'CREATING';

-- the backup the control plane is to start from, until it has
ALTER TABLE cluster ADD COLUMN restore_id uuid;
-- each restore makes a data disk of its own
ALTER TABLE cluster ADD COLUMN data_generation integer NOT NULL DEFAULT 0;
-- the ones before it are deleted
ALTER TABLE cluster ADD COLUMN data_oldest integer NOT NULL DEFAULT 0;
-- a control plane VM with the data of before a restore: it only waits for its end
ALTER TABLE node ADD COLUMN superseded boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE node DROP COLUMN superseded;
ALTER TABLE cluster DROP COLUMN data_oldest;
ALTER TABLE cluster DROP COLUMN data_generation;
ALTER TABLE cluster DROP COLUMN restore_id;
DROP TABLE backup;
