package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestDispatchCRUD(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	var v int
	_ = st.DB().QueryRow("PRAGMA user_version").Scan(&v)
	if v != currentSchemaVersion {
		t.Fatalf("user_version = %d", v)
	}

	if _, err := st.GetDispatch(ctx, "ab12"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	d := Dispatch{
		TaskID: "ab12", ProjectID: "p1", Endpoint: "home", Mode: "interactive-session",
		Branch: "chief/ab12-x", Parameters: map[string]any{"title": "x"},
		Lights: map[string]string{"queued": "done", "env": "active"},
	}
	if err := st.UpsertDispatch(ctx, d); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetDispatch(ctx, "ab12")
	if err != nil {
		t.Fatal(err)
	}
	if got.Stage != "queued" || got.Lights["env"] != "active" || got.Parameters["title"] != "x" || !got.Active() {
		t.Fatalf("got %+v", got)
	}
	created := got.CreatedAt

	got.WorkspaceID = "ws_1"
	got.Stage = "merged"
	now := time.Now()
	got.FinishedAt = &now
	if err := st.UpsertDispatch(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, _ := st.GetDispatch(ctx, "ab12")
	if again.WorkspaceID != "ws_1" || again.Active() || !again.CreatedAt.Equal(created) {
		t.Fatalf("update lost: %+v", again)
	}
	_ = st.UpsertDispatch(ctx, Dispatch{TaskID: "cd34", ProjectID: "p1"})
	active, _ := st.ListDispatches(ctx, true)
	all, _ := st.ListDispatches(ctx, false)
	if len(active) != 1 || active[0].TaskID != "cd34" || len(all) != 2 {
		t.Fatalf("active=%v all=%v", active, all)
	}
	if err := st.DeleteDispatch(ctx, "cd34"); err != nil {
		t.Fatal(err)
	}
	all, _ = st.ListDispatches(ctx, false)
	if len(all) != 1 {
		t.Fatalf("after delete %v", all)
	}
}
