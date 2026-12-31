package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPutGetRoundtrip(t *testing.T) {
	s := openTemp(t)
	data := bytes.Repeat([]byte("peanut"), 1000)
	id, err := s.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 64 {
		t.Fatalf("id length = %d, want 64", len(id))
	}
	got, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("roundtrip mismatch")
	}
}

func TestDedupSameContentOneCopy(t *testing.T) {
	s := openTemp(t)
	data := []byte("identical bytes from two machines")
	id1, err := s.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := s.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 {
		t.Fatalf("same content, different ids: %s vs %s", id1, id2)
	}
	// exactly one file on disk
	matches, _ := filepath.Glob(filepath.Join(s.root(), "*", "*"))
	if len(matches) != 1 {
		t.Fatalf("on-disk copies = %d, want 1: %v", len(matches), matches)
	}
}

func TestDifferentContentDifferentIds(t *testing.T) {
	s := openTemp(t)
	i1, _ := s.Put([]byte("a"))
	i2, _ := s.Put([]byte("b"))
	if i1 == i2 {
		t.Fatal("different content, same id")
	}
	if s.Has("0000") {
		t.Fatal("bogus id should not exist")
	}
}

func TestVerifyChecksum(t *testing.T) {
	s := openTemp(t)
	id, _ := s.Put([]byte("verify me"))
	if err := s.Verify(id); err != nil {
		t.Fatal(err)
	}
}

func TestMachinesAndCounts(t *testing.T) {
	s := openTemp(t)
	if err := s.AddMachine("m-1", "office-pc", "windows"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMachine("m-2", "kitchen-laptop", "linux"); err != nil {
		t.Fatal(err)
	}
	n, err := s.MachineCount()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("machines = %d, want 2", n)
	}
	machines, err := s.Machines()
	if err != nil {
		t.Fatal(err)
	}
	if machines[0].Name != "office-pc" || machines[1].OS != "linux" {
		t.Fatalf("unexpected machines: %+v", machines)
	}
	if err := s.AddFile("f-1", "m-1", `C:\Users\me\doc.txt`, 1700000000, 1234, []string{"abc", "def"}); err != nil {
		t.Fatal(err)
	}
	fc, _ := s.FileCount()
	if fc != 1 {
		t.Fatalf("files = %d, want 1", fc)
	}
}

func TestIntegrity(t *testing.T) {
	s := openTemp(t)
	out, err := s.Integrity()
	if err != nil {
		t.Fatal(err)
	}
	if out != "ok" {
		t.Fatalf("integrity = %q", out)
	}
}

func TestObjectPathFanout(t *testing.T) {
	id := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	p := objectPath("/store", id)
	want := filepath.Join("/store", "ab", "cdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789")
	if p != want {
		t.Fatalf("objectPath = %s, want %s", p, want)
	}
	_ = os.Remove
}
func TestMachineToken(t *testing.T) {
	s := openTemp(t)
	if err := s.AddMachine("m-1", "office-pc", "windows"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineToken("m-1", "tok123"); err != nil {
		t.Fatal(err)
	}
	id, err := s.MachineByToken("tok123")
	if err != nil || id != "m-1" {
		t.Fatalf("MachineByToken = %q, %v", id, err)
	}
	if _, err := s.MachineByToken("nope"); err == nil {
		t.Fatal("expected error for unknown token")
	}
}

func TestFileIDAndRecord(t *testing.T) {
	s := openTemp(t)
	id := FileID("m-1", "docs/a.txt")
	if id == FileID("m-1", "docs/b.txt") {
		t.Fatal("different paths, same id")
	}
	if id != FileID("m-1", "docs/a.txt") {
		t.Fatal("FileID not deterministic")
	}
	if err := s.AddFile(id, "m-1", "docs/a.txt", 123, 456, []string{"obj1", "obj2"}); err != nil {
		t.Fatal(err)
	}
	f, err := s.FileRecord("m-1", "docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != "docs/a.txt" || len(f.Objects) != 2 || f.Objects[1] != "obj2" {
		t.Fatalf("unexpected file record: %+v", f)
	}
}

func TestMachineSchedule(t *testing.T) {
	s := openTemp(t)
	if err := s.AddMachine("m-1", "office-pc", "windows"); err != nil {
		t.Fatal(err)
	}
	machines, _ := s.Machines()
	if machines[0].Schedule != "" {
		t.Fatalf("new machine schedule = %q, want empty", machines[0].Schedule)
	}
	if err := s.SetSchedule("m-1", "10:00"); err != nil {
		t.Fatal(err)
	}
	machines, _ = s.Machines()
	if machines[0].Schedule != "10:00" {
		t.Fatalf("schedule = %q, want 10:00", machines[0].Schedule)
	}
	// unknown machine: silent no-op, no error (consistent with SetLastBackup)
	if err := s.SetSchedule("m-x", "09:00"); err != nil {
		t.Fatalf("SetSchedule unknown machine: %v", err)
	}
	machines, _ = s.Machines()
	if len(machines) != 1 {
		t.Fatalf("no-op update should not create a machine, got %d", len(machines))
	}
}
