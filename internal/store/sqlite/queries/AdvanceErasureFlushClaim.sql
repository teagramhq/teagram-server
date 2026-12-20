-- name: AdvanceErasureFlushClaim :one
UPDATE erasure_flush_claim AS claim
SET "position" = o.seq, generation = claim.generation + 1
FROM erasure_outbox AS o
WHERE claim.epoch = sqlc.arg(epoch)
  AND claim.stream_id = sqlc.arg(stream_id)
  AND claim.holder = sqlc.arg(holder)
  AND claim.generation = sqlc.arg(generation)
  AND claim.generation < 9223372036854775807
  AND o.epoch = claim.epoch
  AND o.stream_id = claim.stream_id
  AND o.seq = sqlc.arg(position)
  AND NOT EXISTS (
      SELECT 1 FROM erasure_flush_confirmation AS c
      WHERE c.epoch = o.epoch AND c.stream_id = o.stream_id AND c.seq = o.seq
  )
  AND (o.seq = 1 OR EXISTS (
      SELECT 1 FROM erasure_flush_confirmation AS p
      WHERE p.epoch = o.epoch AND p.stream_id = o.stream_id AND p.seq = o.seq - 1
  ))
  AND NOT EXISTS (
      SELECT 1 FROM erasure_flush_closed_stream AS x
      WHERE x.epoch = o.epoch AND x.stream_id = o.stream_id
  )
RETURNING generation;
