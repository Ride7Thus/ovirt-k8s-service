-- The application load balancers of the Gateways of a cluster as they were seen last, for the users.

-- +goose Up
CREATE TABLE cluster_load_balancers (
    cluster_id uuid PRIMARY KEY REFERENCES cluster (id) ON DELETE CASCADE,
    items      jsonb NOT NULL DEFAULT '[]',
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE cluster_load_balancers;
