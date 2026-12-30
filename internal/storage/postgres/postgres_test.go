package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/storage/postgres/postgrestest"
)

func TestKeys(t *testing.T) {
	a, b := newKey(), newKey()
	hash, ok := hashKey(a)
	if a == b || !ok || len(hash) != 32 || strings.Contains(string(hash), a) {
		t.Errorf("keys %q and %q, hash %x, %v", a, b, hash, ok)
	}
	if other, _ := hashKey(b); reflect.DeepEqual(hash, other) {
		t.Error("two keys share a hash")
	}
	for _, bad := range []string{"", "sw_", a[:len(a)-1], a + "x", "xx_" + a[3:]} {
		if _, ok := hashKey(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestURLErrorsHidePassword(t *testing.T) {
	const url = "postgres://u:hunter2@host:notaport/db"
	_, err := Open(url)
	for _, err := range []error{err, Migrate(t.Context(), url, slog.New(slog.DiscardHandler))} {
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("got %v", err)
		}
	}
}

// TestServerDown also shows that opening a store needs no server.
func TestServerDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	s, err := Open("postgres://u:hunter2@" + ln.Addr().String() + "/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Authenticate(t.Context(), "not a key"); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("malformed key: %v", err)
	}
	_, err = s.Authenticate(t.Context(), newKey())
	if !errors.Is(err, domain.ErrStateUnavailable) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("server down: %v", err)
	}
	if _, err := s.Keys(t.Context()); !errors.Is(err, domain.ErrStateUnavailable) {
		t.Errorf("server down: %v", err)
	}
}

func open(t *testing.T) *Store {
	t.Helper()
	url := postgrestest.URL(t)
	// Replicas may start their migrations together.
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := Migrate(t.Context(), url, slog.New(slog.DiscardHandler)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	s, err := Open(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestIntegrationProjects(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	limits := domain.Limits{RequestsPerMinute: 1, TokensPerMinute: 2, ConcurrentRequests: 3}
	org := must(s.CreateOrganization(ctx, "Acme"))(t)
	team := must(s.CreateTeam(ctx, org.ID, "Search"))(t)
	other := must(s.CreateTeam(ctx, org.ID, "Ads"))(t)
	project := must(s.CreateProject(ctx, team.ID, "ranking", limits))(t)
	must(s.CreateProject(ctx, other.ID, "ranking", limits))(t) // Names are per team.

	_, err := s.CreateOrganization(ctx, "Acme")
	_, err2 := s.CreateTeam(ctx, org.ID, "Search")
	_, err3 := s.CreateProject(ctx, team.ID, "ranking", limits)
	for _, err := range []error{err, err2, err3} {
		if !errors.Is(err, domain.ErrConflict) {
			t.Errorf("repeated name: %v", err)
		}
	}
	_, err = s.CreateTeam(ctx, "org_missing", "x")
	_, err2 = s.CreateProject(ctx, org.ID, "x", limits)
	_, _, err3 = s.CreateKey(ctx, "nul\x00", "x")
	_, err4 := s.SetLimits(ctx, "proj_missing", limits)
	_, err5 := s.RevokeKey(ctx, "key_missing")
	for i, err := range []error{err, err2, err3, err4, err5} {
		if !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("missing resource %d: %v", i, err)
		}
	}

	key, secret, err := s.CreateKey(ctx, project.ID, "ci")
	if err != nil {
		t.Fatal(err)
	}
	second, secondSecret, err := s.CreateKey(ctx, project.ID, "ci") // The ID tells them apart.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, key.Prefix) || len(key.Prefix) != prefixLength || key.Revoked != nil {
		t.Errorf("key: %+v", key)
	}
	var leaked int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM api_keys k WHERE k::text LIKE '%' || $1 || '%'", secret).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("secret stored %d times, %v", leaked, err)
	}

	want := domain.Caller{ProjectID: project.ID, KeyID: key.ID, Limits: limits}
	if got, err := s.Authenticate(ctx, secret); err != nil || got != want {
		t.Errorf("authenticated as %+v, %v", got, err)
	}
	want.Limits.TokensPerMinute = 500
	if p, err := s.SetLimits(ctx, project.ID, want.Limits); err != nil || p.Limits != want.Limits {
		t.Errorf("limits: %+v, %v", p, err)
	}
	if got, err := s.Authenticate(ctx, secret); err != nil || got != want {
		t.Errorf("after a change of limits: %+v, %v", got, err)
	}
	if _, err := s.Authenticate(ctx, newKey()); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("unknown key: %v", err)
	}

	revoked := must(s.RevokeKey(ctx, key.ID))(t)
	if again := must(s.RevokeKey(ctx, key.ID))(t); revoked.Revoked == nil || !again.Revoked.Equal(*revoked.Revoked) {
		t.Errorf("revoked at %v, then %v", revoked.Revoked, again.Revoked)
	}
	if _, err := s.Authenticate(ctx, secret); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("revoked key: %v", err)
	}
	if got, err := s.Authenticate(ctx, secondSecret); err != nil || got.KeyID != second.ID {
		t.Errorf("the project's other key: %+v, %v", got, err)
	}

	if l := must(s.Organizations(ctx))(t); len(l) != 1 || l[0] != org {
		t.Errorf("organizations: %+v", l)
	}
	if l := must(s.Teams(ctx))(t); len(l) != 2 || l[0] != team {
		t.Errorf("teams: %+v", l)
	}
	if l := must(s.Projects(ctx))(t); len(l) != 2 || l[0].Limits != want.Limits {
		t.Errorf("projects: %+v", l)
	}
	if l := must(s.Keys(ctx))(t); len(l) != 2 || l[0].Revoked == nil || l[1].Revoked != nil {
		t.Errorf("keys: %+v", l)
	}
}

func TestIntegrationRecords(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	limits := domain.Limits{RequestsPerMinute: 1, TokensPerMinute: 1, ConcurrentRequests: 1}
	org := must(s.CreateOrganization(ctx, "Acme"))(t)
	team := must(s.CreateTeam(ctx, org.ID, "Search"))(t)
	a := must(s.CreateProject(ctx, team.ID, "a", limits))(t)
	b := must(s.CreateProject(ctx, team.ID, "b", limits))(t)
	key, _, err := s.CreateKey(ctx, a.ID, "ci")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	record := domain.RequestRecord{ID: "r1", ProjectID: a.ID, KeyID: key.ID, RequestedModel: "fast", Outcome: domain.OutcomeCompleted, Started: start, Finished: start.Add(time.Second),
		Attempts: []domain.Attempt{
			{ID: "a1", Number: 1, Provider: "p", Model: "p/x", Outcome: "timeout", Started: start, Finished: start},
			{ID: "a2", Number: 2, Provider: "q", Model: "q/y", Outcome: domain.OutcomeCompleted, Started: start, Finished: start,
				Usage: domain.Usage{Source: domain.Reported, Input: 9, CacheRead: 4, CacheWrite: 1, Output: 7, Total: 16}},
		}}
	if err := s.Record(ctx, record); err != nil {
		t.Fatal(err)
	}
	var attempts, usage, tokens int
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(u.attempt_id), sum(u.input_tokens * 1000 + u.cache_read_tokens * 100 + u.cache_write_tokens * 10 + u.output_tokens)
		FROM requests r JOIN attempts a ON a.request_id = r.id LEFT JOIN usage_events u ON u.attempt_id = a.id WHERE r.project_id = $1`, a.ID).Scan(&attempts, &usage, &tokens); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || usage != 1 || tokens != 9417 {
		t.Errorf("%d attempts, %d with usage, %d", attempts, usage, tokens)
	}

	record.ID, record.ProjectID, record.Attempts = "r2", b.ID, nil
	if err := s.Record(ctx, record); err == nil {
		t.Error("recorded a request under a project that its key does not belong to")
	}
	record.ID, record.ProjectID = "r3", a.ID
	record.Attempts = []domain.Attempt{{ID: "a1", Number: 1}} // Repeats an attempt.
	if err := s.Record(ctx, record); err == nil {
		t.Error("recorded an attempt twice")
	}
	var requests int
	if err := s.pool.QueryRow(context.Background(), "SELECT count(*) FROM requests").Scan(&requests); err != nil || requests != 1 {
		t.Errorf("%d requests, %v: a failed record left something behind", requests, err)
	}
}

// A migration that builds an index blocks writes to its table.
func TestIntegrationBlockedRecords(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	org := must(s.CreateOrganization(ctx, "Acme"))(t)
	team := must(s.CreateTeam(ctx, org.ID, "Search"))(t)
	project := must(s.CreateProject(ctx, team.ID, "a", domain.Limits{RequestsPerMinute: 1, TokensPerMinute: 1, ConcurrentRequests: 1}))(t)
	key, secret, err := s.CreateKey(ctx, project.ID, "ci")
	if err != nil {
		t.Fatal(err)
	}
	// Its own connection, so that the pool is left to the store.
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "BEGIN; LOCK TABLE requests IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 4 * int(s.pool.Config().MaxConns) {
		wg.Go(func() {
			if err := s.Record(ctx, domain.RequestRecord{ID: fmt.Sprint(i), ProjectID: project.ID, KeyID: key.ID, Started: time.Now(), Finished: time.Now()}); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	for range 5 {
		lookup, cancel := context.WithTimeout(ctx, time.Second)
		if _, err := s.Authenticate(lookup, secret); err != nil {
			t.Errorf("while records wait: %v", err)
		}
		cancel()
	}
	if _, err := conn.Exec(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	wg.Wait() // All of them are written in the end.
}
