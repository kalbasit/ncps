-- +goose Up
-- modify "narinfos" table
ALTER TABLE `narinfos` ADD INDEX `narinfo_url` (`url`);

-- +goose Down
-- reverse: modify "narinfos" table
ALTER TABLE `narinfos` DROP INDEX `narinfo_url`;
