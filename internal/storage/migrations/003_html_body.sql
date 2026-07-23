-- mail-cloud schema v2: store original HTML body for full rendering
ALTER TABLE messages ADD COLUMN html_blob BLOB;
