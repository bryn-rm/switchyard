package registry

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers/mock"
)

func TestRegistry(t *testing.T) {
	r := New()
	p := mock.Provider{}
	if err := errors.Join(r.Register(p, "chat"), r.Alias("auto", "mock/chat")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(p, "missing"); !errors.Is(err, domain.ErrModelNotFound) {
		t.Fatal(err)
	}
	if err := r.Register(p, "chat"); err == nil {
		t.Fatal("duplicate model accepted")
	}
	if _, err := r.Resolve("mock/error"); err != domain.ErrModelNotFound {
		t.Fatal(err)
	}
	for _, name := range []string{"mock/chat", "auto"} {
		chain, err := r.Resolve(name)
		if err != nil || len(chain) != 1 {
			t.Fatalf("%s: %+v, %v", name, chain, err)
		}
		m := chain[0].Model
		if chain[0].Provider != p || m.ID != "mock/chat" || m.Upstream != "chat" || m.Deployment != domain.Local || !m.Capabilities.Text {
			t.Fatalf("%s: %+v, %v", name, m, err)
		}
	}
	models := r.Models()
	if len(models) != 2 || models["auto"].ID != "mock/chat" {
		t.Fatalf("models: %+v", models)
	}
	delete(models, "auto")
	if _, err := r.Resolve("auto"); err != nil {
		t.Fatal("caller changed the registry")
	}
}

// placed serves the mock's models under another ID and data policy.
type placed struct {
	mock.Provider
	id     string
	policy domain.DataPolicy
}

func (p placed) ID() string { return p.id }

func (p placed) Model(upstream string) (domain.Model, error) {
	m, err := p.Provider.Model(upstream)
	m.ID, m.Provider, m.DataPolicy = p.id+"/"+upstream, p.id, p.policy
	if p.policy != domain.LocalOnly {
		m.Deployment = domain.Remote
		m.Prices = []domain.Price{{Version: "test", Rates: domain.Rates{Input: 1, CacheRead: 1, CacheWrite: 1, Output: 1}}}
	}
	return m, err
}

func TestAliasChains(t *testing.T) {
	r := New()
	for id, policy := range map[string]domain.DataPolicy{"local": domain.LocalOnly, "own": domain.OperatorHosted, "cloud": domain.ThirdParty} {
		for _, model := range []string{"chat", "error"} {
			if err := r.Register(placed{id: id, policy: policy}, model); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, tc := range []struct {
		chain []string
		ok    bool
	}{
		{[]string{"cloud/chat", "local/chat", "cloud/error"}, true},
		{[]string{"own/chat", "local/chat"}, true},
		{[]string{"local/chat", "local/error"}, true},
		{[]string{"local/chat", "own/chat"}, false},
		{[]string{"local/chat", "local/error", "cloud/chat"}, false},
		{[]string{"own/chat", "cloud/chat"}, false},
		{[]string{"cloud/chat", "cloud/chat"}, false},
		{[]string{"cloud/missing"}, false},
		{nil, false},
	} {
		name := fmt.Sprintf("alias-%d", i)
		err := r.Alias(name, tc.chain...)
		if (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc.chain, err)
			continue
		}
		chain, _ := r.Resolve(name)
		var got []string
		for _, c := range chain {
			got = append(got, c.Model.ID)
		}
		if tc.ok && !slices.Equal(got, tc.chain) {
			t.Errorf("%v: got %v", tc.chain, got)
		}
	}
	for _, name := range []string{"alias-0", "cloud/chat", " "} {
		if err := r.Alias(name, "local/chat"); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	if err := r.Alias("nested", "alias-0"); err == nil {
		t.Error("alias of an alias accepted")
	}
}
