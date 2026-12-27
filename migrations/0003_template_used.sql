-- When a space was first made from the template, or was about to be. No table lists the spaces of users, so this is
-- how a template that is in use is known. It is never set back.
ALTER TABLE muninn_template ADD COLUMN used_at INTEGER;
