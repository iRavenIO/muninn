-- An order to build anew what the search needs, one row a kind. With the two tables below it is all that is known of the
-- order: the cache may be emptied at any moment. The number is the time of the order, or of the last change of the
-- embedding name or length under it.
CREATE TABLE muninn_reindex (
    tenant_id  TEXT NOT NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('meaning', 'all')),
    number     INTEGER NOT NULL, -- in milliseconds; an index says which number it was built for
    name       TEXT NOT NULL,    -- the embedding name that is built to
    dimension  INTEGER NOT NULL DEFAULT 0, -- the length of its vectors, 0 until it is learned
    ordered_by TEXT NOT NULL,
    state      TEXT NOT NULL CHECK (state IN ('running', 'done')),
    counted    INTEGER NOT NULL DEFAULT 0, -- whether items and characters are those of all spaces
    items      INTEGER NOT NULL DEFAULT 0,
    characters INTEGER NOT NULL DEFAULT 0,
    held       TEXT NOT NULL DEFAULT '', -- why it does not go on just now
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, kind)
) STRICT;

-- The spaces that have followed the order. Failed is how many of their collections could not be built anew, reason why
-- the space as a whole could not.
CREATE TABLE muninn_reindex_space (
    tenant_id  TEXT NOT NULL,
    kind       TEXT NOT NULL,
    owner      TEXT NOT NULL,
    number     INTEGER NOT NULL,
    failed     INTEGER NOT NULL DEFAULT 0,
    reason     TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, kind, owner)
) STRICT;

-- The collections that are switched or done, and those that failed. Base is the version of the description before the
-- switch, first the number of the first new segment.
CREATE TABLE muninn_reindex_collection (
    tenant_id  TEXT NOT NULL,
    owner      TEXT NOT NULL,
    file_id    TEXT NOT NULL,
    number     INTEGER NOT NULL,
    state      TEXT NOT NULL CHECK (state IN ('switching', 'done', 'failed', 'waiting')),
    reason     TEXT NOT NULL DEFAULT '',
    base       INTEGER NOT NULL DEFAULT 0,
    first      INTEGER NOT NULL DEFAULT 0,
    missing    INTEGER NOT NULL DEFAULT 0, -- bytes of room that a full space lacks
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, owner, file_id)
) STRICT;

-- The items whose text the embedding did not take for good: they keep their text and have no vector. Item is a sum of
-- the id, never the id.
CREATE TABLE muninn_reindex_item (
    tenant_id  TEXT NOT NULL,
    owner      TEXT NOT NULL,
    file_id    TEXT NOT NULL,
    item       TEXT NOT NULL,
    number     INTEGER NOT NULL,
    reason     TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, owner, file_id, item)
) STRICT;
