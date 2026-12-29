-- The control plane can be replaced: its data is on a disk of its own (resource data-disk).

-- +goose Up
-- the image of the control plane; null until its launch template is made. The catalog may have a newer one
ALTER TABLE cluster ADD COLUMN template_id uuid;
-- since when it is UPDATING
ALTER TABLE cluster ADD COLUMN updating_since timestamptz;

-- +goose Down
ALTER TABLE cluster DROP COLUMN updating_since;
ALTER TABLE cluster DROP COLUMN template_id;
