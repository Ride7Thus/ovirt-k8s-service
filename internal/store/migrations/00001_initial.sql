-- The tables of the service. PostgreSQL 12 is the oldest supported: it comes with the engine.
-- Values of enumerations are those of the API contract and are not repeated here.

-- +goose Up
CREATE TABLE kubernetes_version (
    version     text PRIMARY KEY,
    patch       text NOT NULL,
    template_id uuid NOT NULL,
    status      text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE cluster (
    id                         uuid PRIMARY KEY,
    -- names the objects in the other services: ovks-<short_id>-...
    short_id                   text NOT NULL UNIQUE,
    name                       text NOT NULL UNIQUE,
    -- what the user wants
    kubernetes_version         text NOT NULL REFERENCES kubernetes_version (version),
    control_plane_replicas     integer NOT NULL CHECK (control_plane_replicas IN (1, 3, 5)),
    control_plane_cpu          integer NOT NULL,
    control_plane_memory_gb    integer NOT NULL,
    control_plane_disk_size_gb integer NOT NULL,
    vnic_profile_id            uuid NOT NULL,
    subnet_id                  uuid NOT NULL,
    vip_subnet_id              uuid,
    external_network_id        uuid NOT NULL,
    pod_cidr                   text NOT NULL,
    service_cidr               text NOT NULL,
    ovirt_cluster_id           uuid,
    ssh_authorized_keys        jsonb NOT NULL DEFAULT '[]',
    deletion_protection        boolean NOT NULL DEFAULT false,
    tags                       jsonb NOT NULL DEFAULT '{}',
    -- what there is
    status                     text NOT NULL,
    status_reason              text,
    endpoint                   text,
    -- the address of the API inside of the network of the nodes
    vip_address                text,
    ca_certificate             text,
    platform_version           text,
    issues                     jsonb NOT NULL DEFAULT '[]',
    -- the first answer of the Kubernetes API; from then on the init role never moves
    api_seen_at                timestamptz,
    -- when something happened that the controller should look at now
    touched_at                 timestamptz,
    created_at                 timestamptz NOT NULL DEFAULT now(),
    updated_at                 timestamptz NOT NULL DEFAULT now()
);

-- The steps of the creation, for `progress` of the API.
CREATE TABLE cluster_step (
    cluster_id  uuid NOT NULL REFERENCES cluster (id) ON DELETE CASCADE,
    step        text NOT NULL,
    state       text NOT NULL,
    started_at  timestamptz,
    finished_at timestamptz,
    message     text,
    PRIMARY KEY (cluster_id, step)
);

-- Private keys and tokens; the values are encrypted (internal/seal).
CREATE TABLE cluster_secret (
    cluster_id uuid NOT NULL REFERENCES cluster (id) ON DELETE CASCADE,
    name       text NOT NULL,
    value      bytea NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, name)
);

CREATE TABLE node_group (
    id               uuid PRIMARY KEY,
    cluster_id       uuid NOT NULL REFERENCES cluster (id) ON DELETE CASCADE,
    name             text NOT NULL,
    min_size         integer NOT NULL,
    desired_size     integer NOT NULL,
    max_size         integer NOT NULL,
    cpu              integer NOT NULL,
    memory_gb        integer NOT NULL,
    disk_size_gb     integer NOT NULL,
    labels           jsonb NOT NULL DEFAULT '{}',
    taints           jsonb NOT NULL DEFAULT '[]',
    ovirt_cluster_id uuid,
    vnic_profile_id  uuid,
    -- keys it once had and has no more: they are taken from its nodes
    retired_labels   jsonb NOT NULL DEFAULT '[]',
    retired_taints   jsonb NOT NULL DEFAULT '[]',
    status           text NOT NULL,
    status_reason    text,
    -- since when it has fewer nodes than desired
    short_since      timestamptz,
    -- deleted without draining the nodes
    delete_now       boolean NOT NULL DEFAULT false,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (cluster_id, name),
    -- for the foreign keys that keep a node and its group in one cluster
    UNIQUE (cluster_id, id),
    CHECK (0 <= min_size AND min_size <= desired_size AND desired_size <= max_size)
);

CREATE TABLE node (
    vm_id              uuid PRIMARY KEY,
    cluster_id         uuid NOT NULL REFERENCES cluster (id) ON DELETE CASCADE,
    -- null for the control plane
    node_group_id      uuid,
    name               text NOT NULL,
    role               text NOT NULL,
    -- the control plane node that runs `kubeadm init`
    is_init            boolean NOT NULL DEFAULT false,
    bootstrap_state    text NOT NULL,
    bootstrap_message  text,
    -- SHA-256 of the bootstrap key
    bootstrap_key_hash bytea,
    -- when kubeadm was done on it
    bootstrapped_at    timestamptz,
    lifecycle_state    text,
    kubernetes_ready   boolean NOT NULL DEFAULT false,
    kubelet_version    text,
    internal_ip        text,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (cluster_id, node_group_id) REFERENCES node_group (cluster_id, id) ON DELETE CASCADE,
    CHECK ((role = 'worker') = (node_group_id IS NOT NULL)),
    CHECK (NOT is_init OR role = 'control-plane')
);
CREATE INDEX node_cluster ON node (cluster_id);
-- Two of them would be two etcd clusters with one CA.
CREATE UNIQUE INDEX node_one_init ON node (cluster_id) WHERE is_init;

-- The objects in the other services. The row is written before the object is created, without
-- external_id: after a crash the object is looked for by its name instead of created again.
CREATE TABLE resource (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    cluster_id    uuid NOT NULL REFERENCES cluster (id) ON DELETE CASCADE,
    -- null for an object of the cluster itself
    node_group_id uuid,
    kind          text NOT NULL,
    name          text NOT NULL,
    external_id   text,
    -- when it was last asked for, and it is not known what came of it
    tried_at      timestamptz,
    -- the step of the creation it belongs to
    step          text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (cluster_id, node_group_id) REFERENCES node_group (cluster_id, id)
);
CREATE UNIQUE INDEX resource_of_cluster ON resource (cluster_id, kind) WHERE node_group_id IS NULL;
CREATE UNIQUE INDEX resource_of_node_group ON resource (node_group_id, kind) WHERE node_group_id IS NOT NULL;

CREATE TABLE event (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    cluster_id  uuid NOT NULL REFERENCES cluster (id) ON DELETE CASCADE,
    time        timestamptz NOT NULL DEFAULT now(),
    type        text NOT NULL,
    reason      text NOT NULL,
    message     text NOT NULL,
    resource_id text,
    user_name   text
);
CREATE INDEX event_of_cluster ON event (cluster_id, id DESC);

-- Secrets of the service itself, encrypted (internal/seal).
CREATE TABLE service_secret (
    name       text PRIMARY KEY,
    value      bytea NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- One row: the instance of the service whose controller is active.
CREATE TABLE controller_lease (
    id         smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    holder     text NOT NULL,
    expires_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE controller_lease;
DROP TABLE service_secret;
DROP TABLE event;
DROP TABLE resource;
DROP TABLE node;
DROP TABLE node_group;
DROP TABLE cluster_secret;
DROP TABLE cluster_step;
DROP TABLE cluster;
DROP TABLE kubernetes_version;
