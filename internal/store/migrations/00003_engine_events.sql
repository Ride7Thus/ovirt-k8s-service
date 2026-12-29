-- Events on their way to the event log of the engine. Written together with what they tell of, and
-- deleted once the engine has them. They outlive the cluster.

-- +goose Up
CREATE TABLE engine_event (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    custom_id        integer NOT NULL,
    time             timestamptz NOT NULL DEFAULT now(),
    severity         text NOT NULL,
    message          text NOT NULL,
    vm_id            uuid,
    ovirt_cluster_id uuid
);

-- +goose Down
DROP TABLE engine_event;
