-- +goose Up
-- create index "narinfo_url" to table: "narinfos"
CREATE INDEX "narinfo_url" ON "narinfos" ("url");

-- +goose Down
-- reverse: create index "narinfo_url" to table: "narinfos"
DROP INDEX "narinfo_url";
