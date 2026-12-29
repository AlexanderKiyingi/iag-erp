-- 008 seeded the Mbarara worksite with Mbale's plant code. Mbarara is a plant
-- of its own (mes_plants.code 'mbarara'). Only the seeded value is corrected.
UPDATE erp_worksites SET plant_code = 'mbarara'
 WHERE code = 'MBARARA' AND plant_code = 'mbale';
