package providertest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers"
)

// Reply is one canned HTTP response. A zero Status means 200.
type Reply struct {
	Status int
	Header map[string]string
	Body   string
	Hang   bool // Never finishes. The client must disconnect.
}

// Received is one request as the fixture server saw it.
type Received struct {
	Path   string
	Header http.Header
	Body   map[string]any
}

// Server is an offline stand-in for a provider's HTTP API.
type Server struct {
	URL string

	mu       sync.Mutex
	received []Received
}

// Serve answers each path with the reply from route. Closing the server waits
// for open requests, so an adapter that abandons one fails its test.
func Serve(t *testing.T, route func(path string) Reply) *Server {
	t.Helper()
	s := &Server{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return // The client disconnected.
		}
		got := Received{Path: r.URL.RequestURI(), Header: r.Header}
		if r.Method != http.MethodPost || json.Unmarshal(data, &got.Body) != nil {
			t.Errorf("want a JSON POST, got %s %s", r.Method, data)
		}
		s.mu.Lock()
		s.received = append(s.received, got)
		s.mu.Unlock()

		reply := route(r.URL.Path)
		if reply.Hang {
			if reply.Body != "" {
				io.WriteString(w, reply.Body)
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		for name, value := range reply.Header {
			w.Header().Set(name, value)
		}
		if reply.Status != 0 {
			w.WriteHeader(reply.Status)
		}
		io.WriteString(w, reply.Body)
	}))
	t.Cleanup(server.Close)
	s.URL = server.URL
	return s
}

// Received returns the requests so far.
func (s *Server) Received() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Received(nil), s.received...)
}

// JSON decodes a literal for comparison with a received body.
func JSON(t *testing.T, literal string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(literal), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Failures checks how one adapter classifies replies. Each must become the
// given provider error, compared without its upstream ID, or a request error.
func Failures(t *testing.T, complete func(*testing.T, Reply) error, cases map[string]struct {
	Reply Reply
	Want  error
}) {
	t.Helper()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := complete(t, tc.Reply)
			if pe, ok := got.(*domain.ProviderError); ok {
				anonymous := *pe
				anonymous.UpstreamID = ""
				if want, ok := tc.Want.(*domain.ProviderError); !ok || anonymous != *want {
					t.Errorf("got %+v, want %+v", *pe, tc.Want)
				}
			} else if got != tc.Want {
				t.Errorf("got %v, want %v", got, tc.Want)
			}
		})
	}
}

// Message builds a message with one text block.
func Message(role domain.Role, text string) domain.Message {
	return domain.Message{Role: role, Content: []domain.ContentBlock{{Type: "text", Text: text}}}
}

// Own builds an assistant message carrying the provider's own data.
func Own(provider, data string) domain.Message {
	m := Message(domain.Assistant, "earlier answer")
	m.ProviderData = &domain.ProviderData{Provider: provider, Data: json.RawMessage(data)}
	return m
}

// Catalog checks the metadata of a hosted provider's models. The caller lists
// the features, so that enabling one is a deliberate change there as well.
func Catalog(t *testing.T, p providers.Provider, models []string, features domain.Capabilities) {
	t.Helper()
	if len(models) == 0 {
		t.Error("no models")
	}
	for _, name := range models {
		m, err := p.Model(name)
		if err != nil || m.Validate() != nil {
			t.Errorf("%s: %v, %v", name, err, m.Validate())
		}
		c := m.Capabilities
		c.ContextWindow, c.MaxOutputTokens = 0, 0
		if c != features {
			t.Errorf("%s: got features %+v, want %+v", name, c, features)
		}
		if m.Deployment != domain.Remote || m.DataPolicy != domain.ThirdParty {
			t.Errorf("%s: %s, %s", name, m.Deployment, m.DataPolicy)
		}
	}
}

// SSE encodes JSON values as server-sent events, each on one line.
func SSE(values ...string) string {
	var b strings.Builder
	for _, v := range values {
		b.WriteString("data: " + strings.ReplaceAll(v, "\n", "") + "\n\n")
	}
	return b.String()
}
