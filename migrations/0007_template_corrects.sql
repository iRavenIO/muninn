-- A version may correct the one before it: a space that has not had that one gets the correcting one instead.
ALTER TABLE muninn_template_version ADD COLUMN corrects INTEGER NOT NULL DEFAULT 0;
