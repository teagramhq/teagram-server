-- VALIDATE CONSTRAINT uses a lock mode compatible with ordinary reads and writes.
ALTER TABLE photo_derivatives VALIDATE CONSTRAINT photo_derivatives_m_dimensions_valid;
