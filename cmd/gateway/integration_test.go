package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bryn-rm/switchyard/internal/storage/postgres"
	"github.com/bryn-rm/switchyard/internal/storage/postgres/postgrestest"
)

const testAdminKey = "test-only-admin-key-0000000000000000"

// proxy forwards connections to a service until it is cut.
type proxy struct {
	target string
	ln     net.Listener
	mu     sync.Mutex
	down   bool
	conns  []net.Conn
}

func newProxy(t *testing.T, target string) *proxy {
	p := &proxy{target: target, ln: listen(t)}
	go func() {
		for {
			c, err := p.ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", p.target)
			p.mu.Lock()
			if err != nil || p.down {
				c.Close()
				if up != nil {
					up.Close()
				}
			} else {
				p.conns = append(p.conns, c, up)
				go func() { io.Copy(up, c); up.Close() }()
				go func() { io.Copy(c, up); c.Close() }()
			}
			p.mu.Unlock()
		}
	}()
	t.Cleanup(func() { p.set(true) })
	return p
}

func (p *proxy) set(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
	}
}

// through returns the URL of a service with the proxy in between.
func through(t *testing.T, service string) (string, *proxy) {
	u, err := url.Parse(service)
	if err != nil {
		t.Fatal("invalid service URL")
	}
	p := newProxy(t, u.Host)
	u.Host = p.ln.Addr().String()
	return u.String(), p
}

// replica is one gateway process.
type replica struct {
	t    *testing.T
	cmd  *exec.Cmd
	url  string
	logs chan map[string]any
}

func startReplica(t *testing.T, settings ...string) *replica {
	t.Helper()
	r := &replica{t: t, cmd: exec.Command(os.Args[0]), logs: make(chan map[string]any, 10_000)}
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "SWITCHYARD_") })
	r.cmd.Env = append(append(env, "SWITCHYARD_TEST_PROCESS=1", "SWITCHYARD_ADDR=127.0.0.1:0", "SWITCHYARD_ADMIN_KEY="+testAdminKey), settings...)
	stderr, err := r.cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.cmd.Process.Kill(); r.cmd.Wait() })
	go func() {
		defer close(r.logs)
		for lines := bufio.NewScanner(stderr); lines.Scan(); {
			var line map[string]any
			if json.Unmarshal(lines.Bytes(), &line) != nil {
				line = map[string]any{"msg": "unstructured output: " + lines.Text()}
			}
			r.logs <- line
		}
	}()
	r.url = "http://" + r.wait("gateway listening")["addr"].(string)
	return r
}

func (r *replica) wait(message string) map[string]any {
	r.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case line, ok := <-r.logs:
			if !ok {
				r.t.Fatalf("exited without logging %q", message)
			}
			if line["msg"] == message {
				return line
			}
		case <-timeout:
			r.t.Fatalf("no %q log line", message)
		}
	}
}

// call returns the status, the headers and the decoded body.
func (r *replica) call(key, method, path string, body any) (int, http.Header, map[string]any) {
	r.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	req, err := http.NewRequest(method, r.url+path, bytes.NewReader(data))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, nil // The replica was killed.
	}
	defer resp.Body.Close()
	// Decoding stops early in a stream, and closing it then would cancel it.
	answer, _ := io.ReadAll(resp.Body)
	var got map[string]any
	json.Unmarshal(answer, &got)
	return resp.StatusCode, resp.Header, got
}

func (r *replica) admin(method, path string, body map[string]any) map[string]any {
	r.t.Helper()
	status, _, got := r.call(testAdminKey, method, "/admin/v1/"+path, body)
	if status != 200 && status != 201 {
		r.t.Fatalf("%s %s: %d %v", method, path, status, got)
	}
	return got
}

// project creates a project with one key.
func (r *replica) project(team, name string, requests, tokens, concurrent int) (id, key string) {
	r.t.Helper()
	id = r.admin("POST", "projects", map[string]any{"team_id": team, "name": name,
		"requests_per_minute": requests, "tokens_per_minute": tokens, "concurrent_requests": concurrent})["id"].(string)
	return id, r.admin("POST", "keys", map[string]any{"project_id": id, "name": "test"})["key"].(string)
}

func (r *replica) chat(key, model string, stream bool) (int, http.Header, string) {
	r.t.Helper()
	status, header, got := r.call(key, "POST", "/v1/chat/completions", map[string]any{"model": model, "stream": stream, "max_tokens": 10,
		"messages": []any{map[string]any{"role": "user", "content": "two words"}}})
	code := ""
	if e, ok := got["error"].(map[string]any); ok {
		code = e["code"].(string)
	}
	return status, header, code
}

func (r *replica) expect(key, model string, status int, code string) {
	r.t.Helper()
	if s, _, c := r.chat(key, model, false); s != status || c != code {
		r.t.Errorf("%s: got %d %s, want %d %s", model, s, c, status, code)
	}
}

// deployment is two gateways that share a database and Redis, with two
// projects of one team. The first project has a low request limit.
type deployment struct {
	a, b                      *replica
	redisProxy, databaseProxy *proxy
	conn                      *pgx.Conn // Not through the proxy.
	team                      string
	first, firstKey           string
	second, secondKey         string
}

// TestIntegrationReplicas runs two gateways as an operator would. The steps
// build on each other.
func TestIntegrationReplicas(t *testing.T) {
	database := postgrestest.URL(t)
	redis := os.Getenv("SWITCHYARD_TEST_REDIS_URL")
	if redis == "" {
		t.Skip("needs SWITCHYARD_TEST_REDIS_URL, which make test-integration sets")
	}
	if err := postgres.Migrate(t.Context(), database, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	databaseURL, databaseProxy := through(t, database)
	redisURL, redisProxy := through(t, redis)
	// A short deadline makes the permits of a dead replica expire soon.
	settings := []string{"SWITCHYARD_DATABASE_URL=" + databaseURL, "SWITCHYARD_REDIS_URL=" + redisURL, "SWITCHYARD_REQUEST_TIMEOUT=2s", "SWITCHYARD_ATTEMPT_TIMEOUT=1s"}
	a, b := startReplica(t, settings...), startReplica(t, settings...)

	org := a.admin("POST", "organizations", map[string]any{"name": "Acme"})["id"]
	team := a.admin("POST", "teams", map[string]any{"organization_id": org, "name": "Search"})["id"].(string)
	d := &deployment{a: a, b: b, redisProxy: redisProxy, databaseProxy: databaseProxy, team: team}
	d.first, d.firstKey = a.project(team, "first", 5, 1e6, 100)
	d.second, d.secondKey = a.project(team, "second", 1000, 1e6, 100)

	conn, err := pgx.Connect(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	d.conn = conn

	t.Run("limits are shared, but not between projects", d.testSharedLimits)
	t.Run("a revoked key stops at once on every replica", d.testRevokedKey)
	t.Run("nothing is admitted without Redis or PostgreSQL", d.testOutages)
	t.Run("the permit of a killed replica returns", d.testKilledReplica)
	t.Run("requests are recorded before exit", d.testRecords)
}

// waitForRecords returns once the second project has enough of them. They are
// written after the answer, so an outage could lose the last.
func (d *deployment) waitForRecords(t *testing.T, want int) {
	t.Helper()
	got := 0
	for deadline := time.Now().Add(5 * time.Second); got < want; time.Sleep(5 * time.Millisecond) {
		if err := d.conn.QueryRow(t.Context(), "SELECT count(*) FROM requests WHERE project_id = $1", d.second).Scan(&got); err != nil || time.Now().After(deadline) {
			t.Fatalf("%d of %d requests recorded, %v", got, want, err)
		}
	}
}

func (d *deployment) testSharedLimits(t *testing.T) {
	a, b := d.a, d.b
	for i := range 5 {
		[]*replica{a, b}[i%2].expect(d.firstKey, "mock/chat", 200, "")
	}
	for _, r := range []*replica{a, b} {
		status, header, code := r.chat(d.firstKey, "mock/chat", r == a)
		if status != 429 || code != "project_limit_exceeded" || header.Get("Retry-After") == "" {
			t.Errorf("over the limit: %d %s %v", status, code, header)
		}
		r.expect(d.secondKey, "mock/chat", 200, "")
	}
	b.admin("PATCH", "projects/"+d.first, map[string]any{"requests_per_minute": 60_000, "tokens_per_minute": 1_000_000, "concurrent_requests": 100})
	time.Sleep(20 * time.Millisecond) // Earns 20 requests at the new rate.
	a.expect(d.firstKey, "mock/chat", 200, "")
}

func (d *deployment) testRevokedKey(t *testing.T) {
	a, b := d.a, d.b
	extra := a.admin("POST", "keys", map[string]any{"project_id": d.first, "name": "extra"})
	key := extra["key"].(string)
	b.expect(key, "mock/chat", 200, "")
	a.admin("DELETE", "keys/"+extra["id"].(string), nil)
	for _, r := range []*replica{a, b} {
		r.expect(key, "mock/chat", 401, "invalid_api_key")
		r.expect(testAdminKey, "mock/chat", 401, "invalid_api_key")
		if status, _, _ := r.call(d.firstKey, "GET", "/admin/v1/keys", nil); status != 401 {
			t.Errorf("a project key lists keys: %d", status)
		}
	}
	b.expect(d.firstKey, "mock/chat", 200, "")
}

func (d *deployment) testOutages(t *testing.T) {
	a, b := d.a, d.b
	answered := 2 // By the second project so far.
	for name, p := range map[string]*proxy{"redis": d.redisProxy, "postgres": d.databaseProxy} {
		d.waitForRecords(t, answered)
		answered++
		p.set(true)
		for _, stream := range []bool{false, true} {
			if status, _, code := a.chat(d.secondKey, "mock/chat", stream); status != 503 || code != "gateway_unavailable" {
				t.Errorf("%s down: %d %s", name, status, code)
			}
		}
		for _, probe := range []string{"/healthz", "/readyz"} {
			if status, _, _ := a.call("", "GET", probe, nil); status != 200 {
				t.Errorf("%s down: %s is %d", name, probe, status)
			}
		}
		p.set(false)
		// Each pooled connection that was cut can fail once more.
		deadline := time.Now().Add(5 * time.Second)
		for r, key := range map[*replica]string{a: d.secondKey, b: d.firstKey} {
			for status := 0; status != 200; status, _, _ = r.chat(key, "mock/chat", false) {
				if time.Now().After(deadline) {
					t.Fatalf("%s is back, but requests still get %d", name, status)
				}
			}
		}
	}
}

func (d *deployment) testKilledReplica(t *testing.T) {
	a, b := d.a, d.b
	_, key := a.project(d.team, "third", 1000, 1e6, 1)
	done := make(chan struct{})
	go func() { b.chat(key, "mock/error", false); close(done) }() // Retried for over a second.
	b.wait("attempt failed")
	a.expect(key, "mock/chat", 429, "project_limit_exceeded")
	b.cmd.Process.Kill()
	<-done
	a.expect(key, "mock/chat", 429, "project_limit_exceeded")
	start := time.Now()
	for {
		status, _, _ := a.chat(key, "mock/chat", false)
		if status == 200 {
			break
		}
		if time.Since(start) > 6*time.Second {
			t.Fatalf("still %d", status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (d *deployment) testRecords(t *testing.T) {
	a := d.a
	a.chat(d.secondKey, "mock/chat", true)
	a.cmd.Process.Signal(os.Interrupt)
	var output []string
	for line := range a.logs {
		if m := line["msg"].(string); strings.HasPrefix(m, "unstructured") {
			output = append(output, m)
		}
	}
	if len(output) > 0 {
		t.Errorf("not logged as JSON: %q", output)
	}
	if err := a.cmd.Wait(); err != nil {
		t.Error(err)
	}
	var requests, streams, foreign int
	var tokens int
	err := d.conn.QueryRow(t.Context(), `SELECT count(DISTINCT r.id), count(DISTINCT r.id) FILTER (WHERE r.stream), count(*) FILTER (WHERE k.project_id <> r.project_id), max(u.input_tokens)
		FROM requests r JOIN api_keys k ON k.id = r.api_key_id JOIN attempts a ON a.request_id = r.id JOIN usage_events u ON u.attempt_id = a.id
		WHERE r.project_id = $1 AND r.outcome = 'completed'`, d.second).Scan(&requests, &streams, &foreign, &tokens)
	// Two while the first project was over its limit, one after each outage
	// and the stream. The database was down for the record of none of them.
	if err != nil || requests != 5 || streams != 1 || foreign != 0 || tokens != 2 {
		t.Errorf("%d requests, %d streams, %d under another project's key, %d tokens, %v", requests, streams, foreign, tokens, err)
	}
}

// TestIntegrationForcedShutdown ends a gateway whose requests outlast the drain.
func TestIntegrationForcedShutdown(t *testing.T) {
	database := postgrestest.URL(t)
	redisURL := os.Getenv("SWITCHYARD_TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("needs SWITCHYARD_TEST_REDIS_URL, which make test-integration sets")
	}
	if err := postgres.Migrate(t.Context(), database, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	const running = 5
	arrived := make(chan struct{}, running)
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // Lets the server notice when the gateway leaves.
		if r.URL.Path == "/api/show" {
			io.WriteString(w, `{"capabilities":["completion"]}`)
			return
		}
		arrived <- struct{}{}
		<-r.Context().Done()
	}))
	defer ollama.Close()
	settings := []string{"SWITCHYARD_DATABASE_URL=" + database, "SWITCHYARD_REDIS_URL=" + redisURL, "SWITCHYARD_SHUTDOWN_TIMEOUT=100ms",
		"SWITCHYARD_OLLAMA_URL=" + ollama.URL, "SWITCHYARD_OLLAMA_MODELS=slow"}
	a, b := startReplica(t, settings...), startReplica(t, settings...)
	org := a.admin("POST", "organizations", map[string]any{"name": "Acme"})["id"]
	team := a.admin("POST", "teams", map[string]any{"organization_id": org, "name": "Search"})["id"].(string)
	project, key := a.project(team, "slow", 1000, 1e6, running)

	var wg sync.WaitGroup
	for range running {
		wg.Go(func() { a.chat(key, "ollama/slow", false) })
	}
	for range running {
		<-arrived
	}
	b.expect(key, "mock/chat", 429, "project_limit_exceeded")
	a.cmd.Process.Signal(os.Interrupt)
	for line := range a.logs {
		if m := line["msg"]; m == "limits not settled" || m == "request not recorded" {
			t.Errorf("%v: %v", m, line["error"])
		}
	}
	if a.cmd.Wait() == nil {
		t.Error("cut requests off without reporting a failure")
	}
	wg.Wait()
	b.expect(key, "mock/chat", 200, "") // No permit has to expire first.

	conn, err := pgx.Connect(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var records int
	if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM requests WHERE project_id = $1 AND outcome = 'cancelled'", project).Scan(&records); err != nil || records != running {
		t.Errorf("%d of %d requests recorded, %v", records, running, err)
	}
}
