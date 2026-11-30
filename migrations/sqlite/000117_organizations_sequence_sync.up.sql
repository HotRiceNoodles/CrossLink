-- 000117: nothing to do on SQLite. The PostgreSQL chain repairs organizations_id_seq,
-- which its explicit-id seed in migration 000047 left behind; SQLite derives the next
-- rowid from the largest one in the table (AUTOINCREMENT keeps sqlite_sequence at it),
-- so a seeded row cannot cause a duplicate key here. The version exists so the three
-- chains keep the same tail.
SELECT 1;
