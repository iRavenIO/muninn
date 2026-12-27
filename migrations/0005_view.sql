-- The sections of the safe (71-draupnir-build.md section 5.1): what the portal shows of a space and how. A row holds
-- the owner's words for a section and names of folders, tables and columns of a template; nothing of a person.
CREATE TABLE muninn_view (
  id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, position INTEGER NOT NULL,
  title TEXT NOT NULL, description TEXT NOT NULL DEFAULT '{}', icon TEXT NOT NULL DEFAULT 'folder',
  kind TEXT NOT NULL CHECK (kind IN ('notes','table','form','memory','files')),
  source TEXT NOT NULL, config TEXT NOT NULL DEFAULT '{}', visible_to TEXT NOT NULL DEFAULT '"all"',
  can_edit INTEGER NOT NULL DEFAULT 1, enabled INTEGER NOT NULL DEFAULT 1, min_template_version INTEGER NOT NULL DEFAULT 1,
  version INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
) STRICT;
