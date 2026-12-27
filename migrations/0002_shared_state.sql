-- making: the space has no header yet and nobody reaches it. removed: the header of a deleted space is gone.
ALTER TABLE muninn_shared_space ADD COLUMN state TEXT NOT NULL DEFAULT 'ready' CHECK (state IN ('making','ready','removed'));
