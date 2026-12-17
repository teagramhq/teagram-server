-- name: ConfirmErasureFlushPosition :one
WITH test_clock AS MATERIALIZED (
    SELECT sqlc.narg(test_transaction_at_unix_micros) AS at
), candidate AS MATERIALIZED (
    SELECT outbox.epoch, outbox.stream_id, outbox.seq, outbox.operation_key,
           sqlite_sha256(outbox.record) AS checksum
    FROM erasure_flush_claim AS claim
    JOIN erasure_outbox AS outbox
      ON outbox.epoch = claim.epoch
     AND outbox.stream_id = claim.stream_id
     AND outbox.seq = claim."position"
    WHERE claim.epoch = sqlc.arg(epoch)
      AND claim.stream_id = sqlc.arg(stream_id)
      AND claim."position" = sqlc.arg(seq)
      AND claim.generation = sqlc.arg(generation)
      AND outbox.operation_key = sqlc.arg(operation_key)
), verified AS MATERIALIZED (
    SELECT candidate.*
    FROM candidate
    WHERE candidate.checksum = sqlc.arg(checksum)
      AND (
          candidate.seq = 1
          OR EXISTS (
              SELECT 1 FROM erasure_flush_confirmation AS predecessor
              WHERE predecessor.epoch = candidate.epoch
                AND predecessor.stream_id = candidate.stream_id
                AND predecessor.seq = candidate.seq - 1
          )
      )
      AND NOT EXISTS (
          SELECT 1 FROM erasure_flush_closed_stream AS closed
          WHERE closed.epoch = candidate.epoch
            AND closed.stream_id = candidate.stream_id
      )
)
INSERT INTO erasure_flush_confirmation (
    epoch, stream_id, seq, operation_key, checksum, arrival_seq, proof_kind
)
SELECT verified.epoch, verified.stream_id, verified.seq, verified.operation_key,
       verified.checksum, sqlc.arg(arrival_seq), sqlc.arg(proof_kind)
FROM verified
CROSS JOIN test_clock
WHERE true
ON CONFLICT DO NOTHING
RETURNING 1;
