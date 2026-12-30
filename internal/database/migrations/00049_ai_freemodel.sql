-- AI gateway: FreeModel, whose free tokens answer chats before AvalAI is asked. Off until an administrator switches it on.

-- +goose Up

INSERT INTO ai_providers (key) VALUES ('freemodel');

-- +goose Down

DELETE FROM ai_providers WHERE key = 'freemodel';
