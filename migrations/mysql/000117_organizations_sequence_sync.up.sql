-- 000117: nothing to do on MySQL. The PostgreSQL chain repairs organizations_id_seq,
-- which its explicit-id seed in migration 000047 left behind; InnoDB takes the next
-- AUTO_INCREMENT value from the largest id itself, so a seeded row cannot cause a
-- duplicate key here. The version exists so the three chains keep the same tail.
SELECT 1;
