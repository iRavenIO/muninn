-- A template has at most one draft, one waiting and one active version (80-migrations.md section 7.1).
CREATE UNIQUE INDEX muninn_template_version_draft ON muninn_template_version (tenant_id, template_id) WHERE state = 'draft';
CREATE UNIQUE INDEX muninn_template_version_waiting ON muninn_template_version (tenant_id, template_id) WHERE state = 'waiting';
CREATE UNIQUE INDEX muninn_template_version_active ON muninn_template_version (tenant_id, template_id) WHERE state = 'active';
