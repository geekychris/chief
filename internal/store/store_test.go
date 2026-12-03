package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "chief.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestProjectRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	if ps, err := s.ListProjects(ctx); err != nil || len(ps) != 0 {
		t.Fatalf("empty list: %v %v", ps, err)
	}
	if _, err := s.GetProject(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}

	zeta := Project{ID: "p2", Path: "/w/zeta", Name: "zeta", SpawnMode: "manual", State: "idle"}
	alpha := Project{ID: "p1", Path: "/w/alpha", Name: "alpha", SpawnMode: "manual", State: "idle"}
	for _, p := range []Project{zeta, alpha} {
		if err := s.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := s.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Name != "alpha" || ps[1].Name != "zeta" {
		t.Fatalf("want ordered by name, got %+v", ps)
	}
	for _, sel := range []string{"p1", "/w/alpha", "alpha"} {
		got, err := s.GetProject(ctx, sel)
		if err != nil || got.ID != "p1" || got.Path != "/w/alpha" {
			t.Errorf("GetProject(%q) = %+v, %v", sel, got, err)
		}
	}
	if err := s.CreateProject(ctx, Project{ID: "p3", Path: "/w/alpha", Name: "dup", SpawnMode: "manual", State: "idle"}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate path: want ErrConflict, got %v", err)
	}
	if err := s.DeleteProject(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProject(ctx, "p1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete want ErrNotFound, got %v", err)
	}
	if err := s.DeleteProject(ctx, "alpha"); err != nil {
		t.Errorf("delete should be idempotent: %v", err)
	}
}
