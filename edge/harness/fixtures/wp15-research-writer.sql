UPDATE journal_entries SET note='committed-during-research'
WHERE entry_uuid='51030000-0000-4000-8000-000000000001';
INSERT INTO journal_entry_values(entry_uuid,attribute_code,group_index,value_text)
VALUES ('51030000-0000-4000-8000-000000000001','attr.observation_text',10,'new research value');
INSERT INTO journal_vocab_mappings(term_code,scheme_uri,scheme_version,mapping_role,external_id,source_uri)
VALUES ('fixture-unit','urn:fixture:post-commit','1','unit_of_measure','fixture-committed',NULL);
