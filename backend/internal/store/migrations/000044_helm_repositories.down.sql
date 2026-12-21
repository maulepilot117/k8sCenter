DELETE FROM helm_source_links WHERE kind IN ('oci', 'repository') OR method = 'installed';
ALTER TABLE helm_source_links DROP CONSTRAINT IF EXISTS helm_source_links_kind_check;
ALTER TABLE helm_source_links ADD CONSTRAINT helm_source_links_kind_check
    CHECK (kind IN ('artifacthub', 'repo'));
ALTER TABLE helm_source_links DROP CONSTRAINT IF EXISTS helm_source_links_method_check;
ALTER TABLE helm_source_links ADD CONSTRAINT helm_source_links_method_check
    CHECK (method IN ('matched', 'manual'));
DROP TABLE IF EXISTS helm_repositories;
