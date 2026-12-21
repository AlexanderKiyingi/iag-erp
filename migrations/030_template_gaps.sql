-- 030: attendance corrections keep what they replaced.
--
-- A correction by HR or a manager used to overwrite the clock times in place,
-- leaving nothing to show the day was changed or to undo it with. The first
-- times a correction replaced are kept beside the new ones, with who changed
-- them and when; undoing puts them back.
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS corrected_at TIMESTAMPTZ;
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS corrected_by_employee_no TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS correction_note TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS original_clock_in TIMESTAMPTZ;
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS original_clock_out TIMESTAMPTZ;
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS original_status TEXT NOT NULL DEFAULT '';
-- When a correction was last undone: with corrected_at it gives the day a
-- change time that only moves forward, which is how the app knows to re-read.
ALTER TABLE erp_attendance_records ADD COLUMN IF NOT EXISTS correction_undone_at TIMESTAMPTZ;

-- Calibration: HR agrees the final rating; a changed rating says why, kept
-- apart from what the manager wrote.
ALTER TABLE erp_performance_reviews ADD COLUMN IF NOT EXISTS calibration_note TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_performance_reviews ADD COLUMN IF NOT EXISTS calibrated_by_employee_no TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_performance_reviews ADD COLUMN IF NOT EXISTS calibrated_at TIMESTAMPTZ;
-- A review started again from draft says who did it and when.
ALTER TABLE erp_performance_reviews ADD COLUMN IF NOT EXISTS reset_by_employee_no TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_performance_reviews ADD COLUMN IF NOT EXISTS reset_at TIMESTAMPTZ;

-- Who takes over the person's reports can be named when a dismissal is
-- proposed; the approver may still name somebody else.
ALTER TABLE erp_dismissals ADD COLUMN IF NOT EXISTS successor_employee_no TEXT NOT NULL DEFAULT '';
