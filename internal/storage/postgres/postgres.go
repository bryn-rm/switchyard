// Package postgres stores projects, keys and the records of their requests.
package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/storage/postgres/db"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	pool *pgxpool.Pool
	q    *db.Queries
	// recording has a place for each connection that records may use at once. If
	// writes stall, the others can still look up keys.
	recording chan struct{}
}

// errURL replaces parsing errors, which can repeat the password.
var errURL = errors.New("invalid PostgreSQL URL")

// Open checks the URL but does not connect yet, so that the gateway can start
// before the database does.
func Open(url string) (*Store, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errURL
	}
	// A connection that hangs must leave time to try another.
	config.PingTimeout = 500 * time.Millisecond
	config.MaxConns = max(2, config.MaxConns) // One for records and one for the rest.
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		return nil, fmt.Errorf("PostgreSQL pool: %w", err)
	}
	return &Store{pool: pool, q: db.New(pool), recording: make(chan struct{}, config.MaxConns/2)}, nil
}

func (s *Store) Close() { s.pool.Close() }

// Migrate applies the missing migrations. A lock in the database makes
// concurrent runs wait for each other.
func Migrate(ctx context.Context, url string, logger *slog.Logger) error {
	config, err := pgx.ParseConfig(url)
	if err != nil {
		return errURL
	}
	conn := stdlib.OpenDB(*config)
	defer conn.Close()
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 120)) // Try every second for two minutes.
	if err != nil {
		return err
	}
	p, err := goose.NewProvider(goose.DialectPostgres, conn, files, goose.WithSessionLocker(locker))
	if err != nil {
		return err
	}
	results, err := p.Up(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	version, err := p.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	logger.Info("database migrated", "applied", len(results), "version", version)
	return nil
}

// Authenticate returns the caller for a key that exists and is not revoked. It
// asks the database every time, so a revoked key stops working at once.
func (s *Store) Authenticate(ctx context.Context, key string) (domain.Caller, error) {
	hash, ok := hashKey(key)
	if !ok {
		return domain.Caller{}, domain.ErrInvalidKey
	}
	row, err := s.q.Authenticate(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Caller{}, domain.ErrInvalidKey
	}
	if err != nil {
		return domain.Caller{}, unavailable(err)
	}
	return domain.Caller{ProjectID: row.ProjectID, KeyID: row.KeyID, Limits: limits(row.RequestsPerMinute, row.TokensPerMinute, row.ConcurrentRequests)}, nil
}

func (s *Store) CreateOrganization(ctx context.Context, name string) (domain.Organization, error) {
	row, err := s.q.CreateOrganization(ctx, db.CreateOrganizationParams{ID: newID("org"), Name: name})
	return domain.Organization{ID: row.ID, Name: row.Name, Created: row.CreatedAt}, translate(err)
}

func (s *Store) Organizations(ctx context.Context) ([]domain.Organization, error) {
	rows, err := s.q.ListOrganizations(ctx)
	return convert(rows, err, func(r db.Organization) domain.Organization {
		return domain.Organization{ID: r.ID, Name: r.Name, Created: r.CreatedAt}
	})
}

func (s *Store) CreateTeam(ctx context.Context, organization, name string) (domain.Team, error) {
	row, err := s.q.CreateTeam(ctx, db.CreateTeamParams{ID: newID("team"), OrganizationID: organization, Name: name})
	return team(row), translate(err)
}

func (s *Store) Teams(ctx context.Context) ([]domain.Team, error) {
	rows, err := s.q.ListTeams(ctx)
	return convert(rows, err, team)
}

func (s *Store) CreateProject(ctx context.Context, team, name string, l domain.Limits) (domain.Project, error) {
	row, err := s.q.CreateProject(ctx, db.CreateProjectParams{ID: newID("proj"), TeamID: team, Name: name,
		RequestsPerMinute: int32(l.RequestsPerMinute), TokensPerMinute: int32(l.TokensPerMinute), ConcurrentRequests: int32(l.ConcurrentRequests)})
	return project(row), translate(err)
}

func (s *Store) Projects(ctx context.Context) ([]domain.Project, error) {
	rows, err := s.q.ListProjects(ctx)
	return convert(rows, err, project)
}

func (s *Store) SetLimits(ctx context.Context, id string, l domain.Limits) (domain.Project, error) {
	row, err := s.q.SetLimits(ctx, db.SetLimitsParams{ID: id,
		RequestsPerMinute: int32(l.RequestsPerMinute), TokensPerMinute: int32(l.TokensPerMinute), ConcurrentRequests: int32(l.ConcurrentRequests)})
	return project(row), translate(err)
}

// CreateKey also returns the secret, which cannot be recovered later.
func (s *Store) CreateKey(ctx context.Context, project, name string) (domain.Key, string, error) {
	secret := newKey()
	hash, _ := hashKey(secret)
	row, err := s.q.CreateKey(ctx, db.CreateKeyParams{ID: newID("key"), ProjectID: project, Name: name, Prefix: secret[:prefixLength], Hash: hash})
	if err != nil {
		return domain.Key{}, "", translate(err)
	}
	return key(row), secret, nil
}

func (s *Store) Keys(ctx context.Context) ([]domain.Key, error) {
	rows, err := s.q.ListKeys(ctx)
	return convert(rows, err, key)
}

func (s *Store) RevokeKey(ctx context.Context, id string) (domain.Key, error) {
	row, err := s.q.RevokeKey(ctx, id)
	return key(row), translate(err)
}

// Record stores a finished request with its attempts, or nothing.
func (s *Store) Record(ctx context.Context, r domain.RequestRecord) error {
	select {
	case s.recording <- struct{}{}:
		defer func() { <-s.recording }()
	case <-ctx.Done():
		return fmt.Errorf("waiting for earlier records: %w", ctx.Err())
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if err := q.RecordRequest(ctx, db.RecordRequestParams{ID: r.ID, ProjectID: r.ProjectID, ApiKeyID: r.KeyID,
			RequestedModel: r.RequestedModel, Stream: r.Stream, Outcome: r.Outcome, StartedAt: r.Started, FinishedAt: r.Finished}); err != nil {
			return err
		}
		for _, a := range r.Attempts {
			if err := q.RecordAttempt(ctx, db.RecordAttemptParams{ID: a.ID, RequestID: r.ID, Number: int32(a.Number),
				Provider: a.Provider, Model: a.Model, Outcome: a.Outcome, StartedAt: a.Started, FinishedAt: a.Finished}); err != nil {
				return err
			}
			u := a.Usage
			if u.Source == domain.UsageUnknown {
				continue
			}
			if err := q.RecordUsage(ctx, db.RecordUsageParams{AttemptID: a.ID, Source: string(u.Source), InputTokens: int64(u.Input),
				CacheReadTokens: int64(u.CacheRead), CacheWriteTokens: int64(u.CacheWrite), OutputTokens: int64(u.Output)}); err != nil {
				return err
			}
		}
		return nil
	})
}

func team(r db.Team) domain.Team {
	return domain.Team{ID: r.ID, OrganizationID: r.OrganizationID, Name: r.Name, Created: r.CreatedAt}
}

func project(r db.Project) domain.Project {
	return domain.Project{ID: r.ID, TeamID: r.TeamID, Name: r.Name, Created: r.CreatedAt,
		Limits: limits(r.RequestsPerMinute, r.TokensPerMinute, r.ConcurrentRequests)}
}

func key(r db.ApiKey) domain.Key {
	return domain.Key{ID: r.ID, ProjectID: r.ProjectID, Name: r.Name, Prefix: r.Prefix, Created: r.CreatedAt, Revoked: r.RevokedAt}
}

func limits(requests, tokens, concurrent int32) domain.Limits {
	return domain.Limits{RequestsPerMinute: int(requests), TokensPerMinute: int(tokens), ConcurrentRequests: int(concurrent)}
}

func convert[R, T any](rows []R, err error, f func(R) T) ([]T, error) {
	if err != nil {
		return nil, translate(err)
	}
	items := make([]T, len(rows))
	for i, r := range rows {
		items[i] = f(r)
	}
	return items, nil
}

// translate maps errors of management queries to domain errors.
func translate(err error) error {
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return domain.ErrNotFound
	// foreign_key_violation, or an ID with characters that no ID can have
	case errors.As(err, &pe) && (pe.Code == "23503" || pe.Code == "22021"):
		return domain.ErrNotFound
	case errors.As(err, &pe) && pe.Code == "23505": // unique_violation
		return domain.ErrConflict
	}
	return unavailable(err)
}

// unavailable keeps only the text, so that a timeout of the database is not
// mistaken for one of the request.
func unavailable(err error) error {
	return fmt.Errorf("%w: PostgreSQL: %v", domain.ErrStateUnavailable, err)
}
