-- A version of Kubernetes has an image of each operating system; a cluster has one of them.

-- +goose Up
CREATE TABLE kubernetes_version_image (
    version     text NOT NULL REFERENCES kubernetes_version (version) ON DELETE CASCADE,
    os          text NOT NULL,
    patch       text NOT NULL,
    template_id uuid NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (version, os)
);
-- there was no other image before
INSERT INTO kubernetes_version_image (version, os, patch, template_id, created_at, updated_at)
SELECT version, 'rocky-9', patch, template_id, created_at, updated_at FROM kubernetes_version;

ALTER TABLE kubernetes_version ADD COLUMN default_os text NOT NULL DEFAULT 'rocky-9';
ALTER TABLE kubernetes_version ALTER COLUMN default_os DROP DEFAULT;
ALTER TABLE kubernetes_version DROP COLUMN patch;
ALTER TABLE kubernetes_version DROP COLUMN template_id;
-- deferred: a version is written before its image
ALTER TABLE kubernetes_version ADD CONSTRAINT kubernetes_version_default_image
    FOREIGN KEY (version, default_os) REFERENCES kubernetes_version_image (version, os) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE cluster ADD COLUMN os text NOT NULL DEFAULT 'rocky-9';
ALTER TABLE cluster ALTER COLUMN os DROP DEFAULT;
ALTER TABLE cluster ADD CONSTRAINT cluster_image
    FOREIGN KEY (kubernetes_version, os) REFERENCES kubernetes_version_image (version, os);

-- +goose Down
ALTER TABLE cluster DROP COLUMN os;
ALTER TABLE kubernetes_version ADD COLUMN patch text;
ALTER TABLE kubernetes_version ADD COLUMN template_id uuid;
UPDATE kubernetes_version v SET patch = i.patch, template_id = i.template_id
FROM kubernetes_version_image i WHERE i.version = v.version AND i.os = v.default_os;
ALTER TABLE kubernetes_version ALTER COLUMN patch SET NOT NULL;
ALTER TABLE kubernetes_version ALTER COLUMN template_id SET NOT NULL;
ALTER TABLE kubernetes_version DROP COLUMN default_os;
DROP TABLE kubernetes_version_image;
