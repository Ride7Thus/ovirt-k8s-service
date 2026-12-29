-- Every node group has an operating system and an image of its own.

-- +goose Up
ALTER TABLE node_group ADD COLUMN kubernetes_version text;
ALTER TABLE node_group ADD COLUMN os text;
-- the image its nodes have; the catalog may have a newer one
ALTER TABLE node_group ADD COLUMN patch text;
ALTER TABLE node_group ADD COLUMN template_id uuid;
-- all nodes had the operating system of the cluster before; nobody knows whether the image is still
-- the one of the catalog, and if not, the nodes are replaced
UPDATE node_group g SET kubernetes_version = i.version, os = i.os, patch = i.patch, template_id = i.template_id
    FROM cluster c JOIN kubernetes_version_image i ON i.version = c.kubernetes_version AND i.os = c.os WHERE c.id = g.cluster_id;
ALTER TABLE node_group ALTER COLUMN kubernetes_version SET NOT NULL;
ALTER TABLE node_group ALTER COLUMN os SET NOT NULL;
ALTER TABLE node_group ALTER COLUMN patch SET NOT NULL;
ALTER TABLE node_group ALTER COLUMN template_id SET NOT NULL;
ALTER TABLE node_group ADD CONSTRAINT node_group_image
    FOREIGN KEY (kubernetes_version, os) REFERENCES kubernetes_version_image (version, os);

-- +goose Down
ALTER TABLE node_group DROP COLUMN template_id;
ALTER TABLE node_group DROP COLUMN patch;
ALTER TABLE node_group DROP COLUMN os;
ALTER TABLE node_group DROP COLUMN kubernetes_version;
