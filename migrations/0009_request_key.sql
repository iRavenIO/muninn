-- The Idempotency-Keys of the service store, as pkg/once of Odin keeps them: hashes of the caller, the key and the
-- request, the id of what the request made, and its answer. A key lives 24 hours.
CREATE TABLE muninn_request_key (
  place TEXT PRIMARY KEY, user TEXT NOT NULL, request TEXT NOT NULL,
  run TEXT NOT NULL, claimed_until INTEGER NOT NULL,
  made TEXT NOT NULL DEFAULT '', answer TEXT, ends_at INTEGER NOT NULL
) STRICT;
CREATE INDEX muninn_request_key_end ON muninn_request_key (ends_at);
CREATE INDEX muninn_request_key_user ON muninn_request_key (user) WHERE user <> '';

-- Muninn's own: the answer that tells of a thing goes when the thing is deleted.
CREATE INDEX muninn_request_key_made ON muninn_request_key (made) WHERE made <> '';
