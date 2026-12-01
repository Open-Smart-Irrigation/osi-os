UPDATE journal_entries SET note='committed-during-export'
WHERE entry_uuid='51030000-0000-4000-8000-000000000001';
INSERT INTO journal_entry_values(entry_uuid,attribute_code,group_index,value_text)
VALUES ('51030000-0000-4000-8000-000000000001','attr.observation_text',9,'new-column-cell');
