package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPutListDelete(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := Runner{Name: "pumi-a-0123abcd", Repository: "o/r", ScaleSet: "a", RunnerID: 42}
	if err := s.Put(r); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runners", "junk.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.List()
	if err == nil {
		t.Error("a broken file was not reported")
	}
	if len(got) != 1 || got[0] != r {
		t.Fatalf("List = %+v", got)
	}
	if err := s.Delete(r.Name); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(r.Name); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if err := s.Put(Runner{Name: "../x"}); err == nil {
		t.Fatal("a name with a path was accepted")
	}
}

func TestCreatedAtRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	if err := s.Put(Runner{Name: "pumi-a-0123abcd", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	got, err := s.List()
	if err != nil || len(got) != 1 || !got[0].CreatedAt.Equal(at) {
		t.Fatalf("List = %+v, %v", got, err)
	}
}
