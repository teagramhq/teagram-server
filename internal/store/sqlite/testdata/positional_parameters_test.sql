-- name: PositionalParameterProbe :one
SELECT $2::bigint AS second_value, $1::bigint AS first_value, $2::bigint AS repeated_second_value;
