ALTER TABLE revisions ADD COLUMN symbol_analyzer_version TEXT NOT NULL DEFAULT '';
ALTER TABLE revisions ADD COLUMN symbol_files_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE symbols ADD COLUMN is_entry INTEGER NOT NULL DEFAULT 0 CHECK (is_entry IN (0, 1));
ALTER TABLE symbols ADD COLUMN parse_error INTEGER NOT NULL DEFAULT 0 CHECK (parse_error IN (0, 1));
