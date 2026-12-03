package archive

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/geekychris/chief/internal/store"
)

func readLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f) // multistream by default
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	sc := bufio.NewScanner(gz)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestAppendGroupsByMonthAndAppends(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "archive")
	w := New(dir)

	if ids, err := w.Append(nil); ids != nil || err != nil {
		t.Fatalf("empty append: %v %v", ids, err)
	}

	jan := time.Date(2026, 1, 31, 23, 0, 0, 0, time.UTC)
	feb := time.Date(2026, 2, 1, 1, 0, 0, 0, time.UTC)
	ids, err := w.Append([]store.Event{
		{ID: 1, Ts: jan, Kind: "a", Payload: `{"x":1}`},
		{ID: 2, Ts: feb, Kind: "b", Payload: `{}`},
		{ID: 3, Ts: jan, ProjectID: "p", Kind: "c", Payload: `{}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []int64{1, 3, 2}) {
		t.Errorf("ids = %v, want [1 3 2]", ids)
	}
	// second sweep appends to the January file.
	if _, err := w.Append([]store.Event{{ID: 4, Ts: jan, Kind: "d", Payload: `{}`}}); err != nil {
		t.Fatal(err)
	}

	janLines := readLines(t, filepath.Join(dir, "2026-01.jsonl.gz"))
	if len(janLines) != 3 {
		t.Fatalf("jan lines = %d, want 3", len(janLines))
	}
	if janLines[0]["kind"] != "a" || janLines[1]["project_id"] != "p" || janLines[2]["kind"] != "d" {
		t.Errorf("unexpected jan content: %v", janLines)
	}
	febLines := readLines(t, filepath.Join(dir, "2026-02.jsonl.gz"))
	if len(febLines) != 1 || febLines[0]["id"].(float64) != 2 {
		t.Errorf("unexpected feb content: %v", febLines)
	}
}
