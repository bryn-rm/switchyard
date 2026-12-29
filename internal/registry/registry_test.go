package registry

import (
	"errors"
	"testing"

	"github.com/bryn-rm/switchyard/internal/domain"
	"github.com/bryn-rm/switchyard/internal/providers/mock"
)

func TestRegistry(t *testing.T) {
	r := New()
	p := mock.Provider{}
	if err := r.Register(p, "chat", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(p, "missing"); !errors.Is(err, domain.ErrModelNotFound) {
		t.Fatal(err)
	}
	if err := r.Register(p, "error", "auto"); err == nil {
		t.Fatal("duplicate alias accepted")
	}
	if _, _, err := r.Resolve("mock/error"); err != domain.ErrModelNotFound {
		t.Fatal("failed registration was partial")
	}
	for _, name := range []string{"mock/chat", "auto"} {
		m, provider, err := r.Resolve(name)
		if err != nil || provider != p || m.ID != "mock/chat" || m.Upstream != "chat" || m.Deployment != domain.Local || !m.Capabilities.Text {
			t.Fatalf("%s: %+v, %v", name, m, err)
		}
	}
	models := r.Models()
	if len(models) != 2 || models["auto"].ID != "mock/chat" {
		t.Fatalf("models: %+v", models)
	}
	delete(models, "auto")
	if _, _, err := r.Resolve("auto"); err != nil {
		t.Fatal("caller changed the registry")
	}
}
