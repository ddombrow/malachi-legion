package store

import (
	"errors"
	"testing"
)

func TestOpenTwiceAndSchema(t *testing.T) {
	home := t.TempDir()
	st, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	// Reopening an existing database leaves it be.
	st.Close()
	if st, err = Open(home); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetMeta("k", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMeta("k", "v2"); err != nil {
		t.Fatal(err)
	}
	if v, err := st.Meta("k"); err != nil || v != "v2" {
		t.Fatalf("meta %q %v", v, err)
	}
	if v, _ := st.Meta("unset"); v != "" {
		t.Fatalf("unset meta %q", v)
	}
	if _, err := st.DB.Exec(`UPDATE schema_version SET n = 999`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Open(home); err == nil {
		t.Fatal("opened a database from a newer legion")
	}
}

func TestErrLockedIsDistinct(t *testing.T) {
	if !locked(errors.New("turso: error: Locking error: Failed locking file 'x'. File is locked by another process")) {
		t.Fatal("Turso's lock error not recognised")
	}
	if locked(errors.New("no such table")) {
		t.Fatal("other errors taken for the lock")
	}
}

func TestNearest(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	put := func(ref, model string, v ...float32) {
		t.Helper()
		if err := st.PutEmbedding("request", ref, model, "h-"+ref, v); err != nil {
			t.Fatal(err)
		}
	}
	put("east", "m", 1, 0, 0)
	put("north", "m", 0, 1, 0)
	put("east-ish", "m", 0.9, 0.2, 0)
	put("west", "m", -1, 0, 0)
	put("other-model", "m2", 1, 0, 0, 0) // other model, other dims: never compared
	put("north", "m", 0, 0.5, 0.1)       // replaces

	got, err := st.Nearest("request", "m", []float32{1, 0.05, 0}, 3, "east")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Ref != "east-ish" || got[1].Ref != "north" || got[2].Ref != "west" {
		t.Fatalf("nearest %+v", got)
	}
	if got[0].Distance >= got[1].Distance {
		t.Fatalf("not nearest first: %+v", got)
	}
	if h, _ := st.EmbeddingHash("request", "north", "m"); h != "h-north" {
		t.Fatalf("hash %q", h)
	}
	if err := st.PutEmbedding("request", "x", "m", "", nil); err == nil {
		t.Fatal("empty vector stored")
	}
}
