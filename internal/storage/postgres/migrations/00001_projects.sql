-- +goose Up
CREATE TABLE organizations (
    id text PRIMARY KEY,
    name text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE teams (
    id text PRIMARY KEY,
    organization_id text NOT NULL REFERENCES organizations (id),
    name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (organization_id, name)
);

CREATE TABLE projects (
    id text PRIMARY KEY,
    team_id text NOT NULL REFERENCES teams (id),
    name text NOT NULL,
    requests_per_minute integer NOT NULL CHECK (requests_per_minute > 0),
    tokens_per_minute integer NOT NULL CHECK (tokens_per_minute > 0),
    concurrent_requests integer NOT NULL CHECK (concurrent_requests > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (team_id, name)
);

-- Only a hash of each key is stored. The prefix helps people recognize a key.
CREATE TABLE api_keys (
    id text PRIMARY KEY,
    project_id text NOT NULL REFERENCES projects (id),
    name text NOT NULL,
    prefix text NOT NULL,
    hash bytea NOT NULL UNIQUE CHECK (octet_length(hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    UNIQUE (project_id, id)
);

-- The composite key makes it impossible to record a request under a project
-- that its key does not belong to.
CREATE TABLE requests (
    id text PRIMARY KEY,
    project_id text NOT NULL,
    api_key_id text NOT NULL,
    requested_model text NOT NULL,
    stream boolean NOT NULL,
    outcome text NOT NULL,
    started_at timestamptz NOT NULL,
    finished_at timestamptz NOT NULL,
    FOREIGN KEY (project_id, api_key_id) REFERENCES api_keys (project_id, id)
);
CREATE INDEX requests_by_project ON requests (project_id, started_at);

CREATE TABLE attempts (
    id text PRIMARY KEY,
    request_id text NOT NULL REFERENCES requests (id),
    number integer NOT NULL CHECK (number > 0),
    provider text NOT NULL,
    model text NOT NULL,
    outcome text NOT NULL,
    started_at timestamptz NOT NULL,
    finished_at timestamptz NOT NULL,
    UNIQUE (request_id, number)
);

-- An attempt without a row here has unknown usage, which is not zero usage.
CREATE TABLE usage_events (
    attempt_id text PRIMARY KEY REFERENCES attempts (id),
    source text NOT NULL,
    input_tokens bigint NOT NULL CHECK (input_tokens >= 0),
    cache_read_tokens bigint NOT NULL CHECK (cache_read_tokens >= 0),
    cache_write_tokens bigint NOT NULL CHECK (cache_write_tokens >= 0),
    output_tokens bigint NOT NULL CHECK (output_tokens >= 0)
);

-- +goose Down
DROP TABLE usage_events, attempts, requests, api_keys, projects, teams, organizations;
