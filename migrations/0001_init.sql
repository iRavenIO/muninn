-- The tables of Muninn (51-muninn-build.md section 2). Every table carries the tenant and when a row was made and
-- last written. A table changed with PATCH also carries the version of the row. Nothing about a space is here:
-- a space is in the object store.

CREATE TABLE muninn_shared_space (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, description TEXT NOT NULL DEFAULT '',
  read TEXT NOT NULL DEFAULT '"all_users"', write TEXT NOT NULL DEFAULT '[]', template_id TEXT, created_by TEXT NOT NULL,
  deleted_at INTEGER, version INTEGER NOT NULL DEFAULT 1,
  tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL) STRICT;

CREATE TABLE muninn_template (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, "for" TEXT NOT NULL CHECK ("for" IN ('user','shared')),
  is_default INTEGER NOT NULL DEFAULT 0, version INTEGER NOT NULL DEFAULT 1,
  tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL) STRICT;

CREATE UNIQUE INDEX muninn_template_default ON muninn_template ("for") WHERE is_default = 1;

-- Here version is the number of the template's version, not of the row.
CREATE TABLE muninn_template_version (template_id TEXT NOT NULL, version INTEGER NOT NULL, steps TEXT NOT NULL, state TEXT NOT NULL,
  made_by TEXT NOT NULL, made_at INTEGER NOT NULL, activated_at INTEGER, spaces_done INTEGER NOT NULL DEFAULT 0, spaces_failed INTEGER NOT NULL DEFAULT 0,
  tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  PRIMARY KEY (template_id, version)) STRICT;

CREATE TABLE muninn_access_request (id TEXT PRIMARY KEY, user TEXT NOT NULL, member TEXT NOT NULL, reason TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('asked','granted','refused','ended')), asked_at INTEGER NOT NULL, answered_at INTEGER, until INTEGER,
  tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL) STRICT;

CREATE INDEX muninn_access_request_user ON muninn_access_request (user, state);
