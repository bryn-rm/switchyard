-- name: CreateOrganization :one
INSERT INTO organizations (id, name) VALUES ($1, $2) RETURNING *;

-- name: ListOrganizations :many
SELECT * FROM organizations ORDER BY created_at, id;

-- name: CreateTeam :one
INSERT INTO teams (id, organization_id, name) VALUES ($1, $2, $3) RETURNING *;

-- name: ListTeams :many
SELECT * FROM teams ORDER BY created_at, id;

-- name: CreateProject :one
INSERT INTO projects (id, team_id, name, requests_per_minute, tokens_per_minute, concurrent_requests)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING *;

-- name: ListProjects :many
SELECT * FROM projects ORDER BY created_at, id;

-- name: SetLimits :one
UPDATE projects SET requests_per_minute = $2, tokens_per_minute = $3, concurrent_requests = $4
WHERE id = $1 RETURNING *;

-- name: CreateKey :one
INSERT INTO api_keys (id, project_id, name, prefix, hash) VALUES ($1, $2, $3, $4, $5) RETURNING *;

-- name: ListKeys :many
SELECT * FROM api_keys ORDER BY created_at, id;

-- name: RevokeKey :one
-- Revoking again keeps the first time.
UPDATE api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE id = $1 RETURNING *;

-- name: Authenticate :one
SELECT k.id AS key_id, p.id AS project_id, p.requests_per_minute, p.tokens_per_minute, p.concurrent_requests
FROM api_keys k JOIN projects p ON p.id = k.project_id
WHERE k.hash = $1 AND k.revoked_at IS NULL;

-- name: RecordRequest :exec
INSERT INTO requests (id, project_id, api_key_id, requested_model, stream, outcome, started_at, finished_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: RecordAttempt :exec
INSERT INTO attempts (id, request_id, number, provider, model, outcome, started_at, finished_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: RecordUsage :exec
INSERT INTO usage_events (attempt_id, source, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens)
VALUES ($1, $2, $3, $4, $5, $6);
