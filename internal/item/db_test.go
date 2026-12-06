package item

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/store"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// fill sets every exported field reachable from v to a value that is not
// its zero value, so a field the database forgets shows up as a difference.
func fill(t *testing.T, v reflect.Value, n *int) {
	*n++
	switch v.Kind() {
	case reflect.String:
		v.SetString("s" + strings.Repeat("x", *n))
	case reflect.Int, reflect.Int64, reflect.Int32:
		v.SetInt(int64(*n))
	case reflect.Float64:
		v.SetFloat(float64(*n) + 0.25)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), n)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 2, 2)
		for i := 0; i < 2; i++ {
			fill(t, s.Index(i), n)
		}
		v.Set(s)
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(time.Date(2026, 12, 6, 10, 0, *n, 123456789, time.FixedZone("x", -5*3600))))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fill(t, v.Field(i), n)
			}
		}
	default:
		t.Fatalf("fill: no rule for %s; teach the test, and the database, about it", v.Type())
	}
}

// Every field of an item survives the database: records are training data.
func TestRoundTrip(t *testing.T) {
	st := open(t)
	want := &Item{}
	n := 0
	fill(t, reflect.ValueOf(want).Elem(), &n)
	want.ID = "20261206-1000-abcd-x"
	want.st, want.dir = st, filepath.Join(st.Home, "items", want.ID)
	if err := want.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := Load(st, "20261206-1000-ab") // by prefix
	if err != nil {
		t.Fatal(err)
	}
	// Compare as JSON (exported fields), with times compared as instants.
	wj, _ := json.Marshal(want)
	gj, _ := json.Marshal(got)
	if string(wj) != string(gj) {
		t.Fatalf("round trip lost something\nwant %s\n got %s", wj, gj)
	}
	if got.Dir() != want.Dir() {
		t.Fatalf("dir %q", got.Dir())
	}

	// Saving again replaces the children rather than adding to them.
	got.Runs = got.Runs[:1]
	got.Checks[0].Tampered = nil
	if err := got.Save(); err != nil {
		t.Fatal(err)
	}
	again, _ := Load(st, got.ID)
	if len(again.Runs) != 1 || len(again.Checks) != 2 || again.Checks[0].Tampered != nil {
		t.Fatalf("resave: %d runs, %d checks, tampered %v", len(again.Runs), len(again.Checks), again.Checks[0].Tampered)
	}
}

func TestNewListLoad(t *testing.T) {
	st := open(t)
	a, err := New(st, "p", "/repo", "first thing")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.Dir(), "request.md")); err != nil {
		t.Fatal(err)
	}
	b, _ := New(st, "", "/repo", "second thing")
	ids, err := List(st)
	if err != nil || len(ids) != 2 {
		t.Fatalf("list %v %v", ids, err)
	}
	if _, err := Load(st, a.ID[:9]); err == nil || !strings.Contains(err.Error(), "matches 2") {
		t.Fatalf("ambiguous prefix: %v", err)
	}
	if _, err := Load(st, "nope"); err == nil {
		t.Fatal("loaded a missing item")
	}
	if _, err := Load(st, "%"); err == nil {
		t.Fatal("a wildcard matched")
	}
	if got, err := Load(st, b.ID); err != nil || got.Request != "second thing" || got.Project != "" {
		t.Fatalf("load %+v %v", got, err)
	}
}

func TestImportLegacy(t *testing.T) {
	st := open(t)
	id := "20261130-1200-beef-old"
	old := Item{ID: id, Repo: "/repo", Branch: "legion/" + id, Request: "old", State: StateAccepted,
		Created: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), Updated: time.Date(2026, 11, 30, 13, 0, 0, 0, time.UTC),
		Decisions: []Decision{{Checkpoint: "result", Decision: "approve", Reason: "fine", At: time.Date(2026, 11, 30, 13, 0, 0, 0, time.UTC)}}}
	b, _ := json.Marshal(old)
	dir := filepath.Join(st.Home, "items", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "item.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := ImportLegacy(st); err != nil || n != 1 {
		t.Fatalf("import: %d %v", n, err)
	}
	if n, err := ImportLegacy(st); err != nil || n != 0 {
		t.Fatalf("second import: %d %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "item.json.imported")); err != nil {
		t.Fatal("item.json not renamed")
	}
	got, err := Load(st, id)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Updated.Equal(old.Updated) || got.Decisions[0].Reason != "fine" {
		t.Fatalf("imported %+v", got)
	}
}
