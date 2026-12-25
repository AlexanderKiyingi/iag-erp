-- Approval chains kept as data (APPROVAL_CHAINS_FROM_DB, default off).
--
-- With the switch on, the payroll and leave desk lists are stored versions
-- (platform-go chainstore) that Finance/HR can edit. A run or leave request
-- pins the version it entered the chain on -- "payroll_run@3" -- so a later
-- edit never changes the desks of something already half approved.
--
-- chain_key is empty until the first hop is recorded, and stays empty for
-- everything that moved while the switch was off (those use the active version
-- if the switch is turned on later). The chainstore's own tables are created at
-- startup by chainstore.EnsureSchema when the switch is on.
--
-- Additive and safe on the running binary: no existing query selects it.

ALTER TABLE erp_payroll_runs
    ADD COLUMN IF NOT EXISTS chain_key TEXT NOT NULL DEFAULT '';

ALTER TABLE erp_leave_requests
    ADD COLUMN IF NOT EXISTS chain_key TEXT NOT NULL DEFAULT '';
