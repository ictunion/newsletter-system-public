-- +goose Up
-- +goose StatementBegin
-- keycloak_sub links a member to their own Keycloak account (the token's
-- sub), so the member self-service routes (/me/...) can find them. orca sends
-- it with the member data; members without an account have none.
ALTER TABLE subscribers ADD COLUMN keycloak_sub TEXT UNIQUE;
ALTER TABLE subscribers ADD CONSTRAINT subscribers_keycloak_sub_member_check
    CHECK (keycloak_sub IS NULL OR member_number IS NOT NULL);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE subscribers DROP COLUMN keycloak_sub;
-- +goose StatementEnd
