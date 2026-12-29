-- The size of a node group may be set by a cluster-autoscaler.

-- +goose Up
ALTER TABLE node_group ADD COLUMN autoscaling boolean NOT NULL DEFAULT false;
-- the VMs it has chosen to go, until they are gone; desired_size is without them already
ALTER TABLE node_group ADD COLUMN leaving jsonb NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE node_group DROP COLUMN leaving;
ALTER TABLE node_group DROP COLUMN autoscaling;
