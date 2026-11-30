-- 000117: migration 000047 seeded the "default" organisation with an explicit id and
-- left organizations_id_seq untouched, so on a fresh PostgreSQL database the first
-- organisation created through the app collides with the seeded row (duplicate key on
-- organizations_pkey). Move the sequence up to the largest id in use. On a database where
-- it is already ahead — every deployment that ever created an organisation — this is a
-- no-op: the sequence is never moved backwards.
SELECT setval('organizations_id_seq',
              GREATEST((SELECT COALESCE(MAX(id), 1) FROM organizations),
                       (SELECT last_value FROM organizations_id_seq)),
              true);
