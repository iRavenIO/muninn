-- Users of whom Heimdall said that they were deleted. A row is written before the message is taken as heard, and works
-- until all of the user's is gone (waiting). It then stays (done): it is how the index service knows that a space
-- without a header belongs to nobody, and was not merely damaged. It holds an id and times, and nothing of a person.
CREATE TABLE muninn_deleted_user (id TEXT PRIMARY KEY, state TEXT NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting','done')),
  tries INTEGER NOT NULL DEFAULT 0, since INTEGER NOT NULL, next_at INTEGER NOT NULL,
  tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL) STRICT;

CREATE INDEX muninn_deleted_user_waiting ON muninn_deleted_user (next_at) WHERE state = 'waiting';
