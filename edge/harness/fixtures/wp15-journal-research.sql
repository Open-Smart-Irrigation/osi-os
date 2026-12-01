INSERT INTO journal_templates(code,version,labels_json,definition_json)
VALUES ('fixture',1,'{}','{"revision":1, "ordered":"template"}');
INSERT INTO journal_layouts(code,version,labels_json,definition_json)
VALUES ('fixture',1,'{}','{ "ordered":"layout", "revision":1 }');

INSERT INTO journal_vocab(code,kind,labels_json,constraints_json,scope,owner_user_uuid,gateway_device_eui,
                          active,deleted_at,created_at,quantity_kind,basis)
VALUES ('fixture-unit','unit','{}','{"dimension":"fixture-distance","to_canonical":{"scale":2,"offset":1}}',
        'custom','51010000-0000-4000-8000-000000000001','0016C001F1000001',1,NULL,'2026-06-01','length','fixture'),
       ('fixture-neighbor-term','attribute','{}','{}','custom','51010000-0000-4000-8000-000000000002',
        '0016C001F1000001',1,NULL,'2026-06-01',NULL,NULL),
       ('fixture-archived-term','attribute','{}','{}','custom','51010000-0000-4000-8000-000000000001',
        '0016C001F1000001',0,'2026-06-02','2026-06-01',NULL,NULL);
INSERT INTO journal_vocab_mappings(term_code,scheme_uri,scheme_version,mapping_role,external_id,source_uri)
VALUES ('fixture-unit','urn:fixture:owner','1','unit_of_measure','fixture-a','  urn:fixture:source  '),
       ('fixture-unit','urn:fixture:owner','1','unit_of_measure','fixture-b','urn:fixture:source'),
       ('fixture-neighbor-term','urn:fixture:neighbor','2','variable','fixture-neighbor',NULL),
       ('fixture-archived-term','urn:fixture:archived','3','variable','fixture-archived',NULL);

UPDATE journal_entries SET author_label='Fixture excluded author',
  voided_by_principal_uuid='51010000-0000-4000-8000-000000000003',
  context_json='{"generator_name":"fixture-weather","generator_version":"3","generator_contract_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}',
  occurred_end='2026-06-02T00:00:00.000Z'
WHERE entry_uuid IN ('51030000-0000-4000-8000-000000000001','51030000-0000-4000-8000-000000001051');
UPDATE journal_entries SET context_json='{broken' WHERE entry_uuid='51030000-0000-4000-8000-000000000002';
UPDATE journal_entries SET layout_version=9,template_version=8 WHERE entry_uuid='51030000-0000-4000-8000-000000000004';

UPDATE journal_entry_values SET entered_unit_code='fixture-unit',entered_value_num=-2.0625
WHERE entry_uuid='51030000-0000-4000-8000-000000001001' AND group_index=1;
INSERT INTO journal_entry_values(entry_uuid,attribute_code,group_index,value_status,unit_code)
VALUES ('51030000-0000-4000-8000-000000000001','attr.observation_text',9,'below_detection','fixture-unit-missing');
