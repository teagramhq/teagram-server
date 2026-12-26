-- A document preview keeps its thumbnail's size when that is under 320 px, so m
-- no longer needs a long side of exactly 320. Photos still get 320 from the
-- writer. The check only widens what is allowed, so the previous binary keeps
-- working. It is added NOT VALID and validated in the next migration so no scan
-- runs under an exclusive lock.

ALTER TABLE photo_derivatives
    DROP CONSTRAINT photo_derivatives_m_dimensions_valid,
    ADD CONSTRAINT photo_derivatives_m_dimensions_valid CHECK (
        m_width IS NULL OR (
            m_width BETWEEN 1 AND 320
            AND m_height BETWEEN 1 AND 320
        )
    ) NOT VALID;
