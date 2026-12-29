-- The persistent volumes of the clusters, each on a disk of the engine with the same id. The row is
-- written before the disk is made and deleted after the disk is gone. There is no ON DELETE
-- CASCADE: a cluster is not forgotten before its disks.

-- +goose Up
CREATE TABLE volume (
    id                uuid PRIMARY KEY,
    cluster_id        uuid NOT NULL REFERENCES cluster (id),
    name              text NOT NULL,
    -- as asked for; the engine has the real size
    size_bytes        bigint NOT NULL CHECK (size_bytes > 0),
    storage_domain_id uuid NOT NULL,
    disk_profile_id   uuid,
    format            text NOT NULL,
    sparse            boolean NOT NULL,
    -- a volume holds no data before it is ready
    state             text NOT NULL CHECK (state IN ('creating', 'ready', 'deleting')),
    -- when the disk was last asked for
    tried_at          timestamptz,
    -- the engine has had the disk
    made              boolean NOT NULL DEFAULT false,
    -- why the disk could not be detached the last time
    problem           text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (cluster_id, name)
);

-- +goose Down
DROP TABLE volume;
