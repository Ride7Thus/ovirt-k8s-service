-- The address of the API by name, for the VMs in the network of the cluster. NULL: that network has no DNS.

-- +goose Up
ALTER TABLE cluster ADD COLUMN internal_endpoint text;

-- +goose Down
ALTER TABLE cluster DROP COLUMN internal_endpoint;
