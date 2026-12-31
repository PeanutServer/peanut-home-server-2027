package store

import (
	"bytes"
	"testing"
)

// D8: multi-user accounts, ownership, cascades, GC.

func mustUser(t *testing.T, s *Store, username, role string) string {
	t.Helper()
	id, err := s.CreateUser(username, "hash-"+username, role)
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", username, err)
	}
	return id
}

func TestUserCRUD(t *testing.T) {
	s := openTemp(t)

	aid := mustUser(t, s, "alice", RoleAdmin)
	uid := mustUser(t, s, "bob", RoleUser)

	// Lookup by username + by id.
	u, err := s.GetUserByUsername("alice")
	if err != nil || u.ID != aid || u.Role != RoleAdmin {
		t.Fatalf("GetUserByUsername(alice) = %+v, err %v", u, err)
	}
	u, err = s.GetUser(uid)
	if err != nil || u.Username != "bob" || u.Role != RoleUser {
		t.Fatalf("GetUser(bob) = %+v, err %v", u, err)
	}

	// Counts.
	if n, _ := s.UserCount(); n != 2 {
		t.Fatalf("UserCount = %d, want 2", n)
	}
	if n, _ := s.RoleCount(RoleAdmin); n != 1 {
		t.Fatalf("RoleCount(admin) = %d, want 1", n)
	}
	if n, _ := s.RoleCount(RoleUser); n != 1 {
		t.Fatalf("RoleCount(user) = %d, want 1", n)
	}

	// List carries both accounts (order-independent: created
	// timestamps can collide within the same second).
	users, err := s.ListUsers()
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsers = %+v, err %v", users, err)
	}
	byname := map[string]string{}
	for _, u := range users {
		byname[u.Username] = u.Role
	}
	if byname["alice"] != RoleAdmin || byname["bob"] != RoleUser {
		t.Fatalf("ListUsers roles = %v", byname)
	}

	// Duplicate username is refused.
	if _, err := s.CreateUser("alice", "x", RoleUser); err != ErrUsernameTaken {
		t.Fatalf("duplicate username err = %v, want ErrUsernameTaken", err)
	}

	// Rename works; renaming onto a taken username is refused.
	if err := s.SetUsername(uid, "bobby"); err != nil {
		t.Fatalf("SetUsername: %v", err)
	}
	if u, _ := s.GetUser(uid); u.Username != "bobby" {
		t.Fatalf("after rename username = %q", u.Username)
	}
	if err := s.SetUsername(uid, "alice"); err != ErrUsernameTaken {
		t.Fatalf("rename onto taken err = %v, want ErrUsernameTaken", err)
	}

	// Password rotation + role change.
	if err := s.SetUserPasshash(uid, "newhash"); err != nil {
		t.Fatalf("SetUserPasshash: %v", err)
	}
	if u, _ := s.GetUser(uid); u.PassHash != "newhash" {
		t.Fatalf("after rotation passhash = %q", u.PassHash)
	}
	if err := s.SetUserRole(uid, RoleAdmin); err != nil {
		t.Fatalf("SetUserRole: %v", err)
	}
	if u, _ := s.GetUser(uid); u.Role != RoleAdmin {
		t.Fatalf("after promotion role = %q", u.Role)
	}
}

func TestMachineOwnership(t *testing.T) {
	s := openTemp(t)
	uid := mustUser(t, s, "alice", RoleUser)

	if err := s.AddMachine("m1", "laptop", "linux"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMachine("m2", "desktop", "linux"); err != nil {
		t.Fatal(err)
	}

	// Unassigned by default.
	ms, _ := s.Machines()
	for _, m := range ms {
		if m.Owner != "" {
			t.Fatalf("machine %s owner = %q, want empty", m.ID, m.Owner)
		}
	}

	// Assign m1 to alice; ownership queries reflect it.
	if err := s.SetMachineOwner("m1", uid); err != nil {
		t.Fatal(err)
	}
	ids, err := s.MachinesByOwner(uid)
	if err != nil || len(ids) != 1 || ids[0] != "m1" {
		t.Fatalf("MachinesByOwner = %v, err %v", ids, err)
	}
	ms, _ = s.Machines()
	for _, m := range ms {
		want := ""
		if m.ID == "m1" {
			want = uid
		}
		if m.Owner != want {
			t.Fatalf("machine %s owner = %q, want %q", m.ID, m.Owner, want)
		}
	}

	// Reassignment moves the nut; "" unassigns.
	if err := s.SetMachineOwner("m2", uid); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineOwner("m1", ""); err != nil {
		t.Fatal(err)
	}
	ids, _ = s.MachinesByOwner(uid)
	if len(ids) != 1 || ids[0] != "m2" {
		t.Fatalf("after reassignment MachinesByOwner = %v", ids)
	}

	// Rename still works alongside ownership.
	if err := s.SetMachineName("m2", "office-desktop"); err != nil {
		t.Fatal(err)
	}
	if name, _, err := s.Machine("m2"); err != nil || name != "office-desktop" {
		t.Fatalf("Machine(m2) = %q, err %v", name, err)
	}
}

// putFile indexes a fake file on a machine pointing at the given objects.
func putFile(t *testing.T, s *Store, machine, path string, objs []string) {
	t.Helper()
	if err := s.AddFile(FileID(machine, path), machine, path, 1000, 10, objs); err != nil {
		t.Fatalf("AddFile(%s): %v", path, err)
	}
}

func putObj(t *testing.T, s *Store, content string) string {
	t.Helper()
	id, err := s.Put(bytes.Repeat([]byte(content), 64))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Deleting a user cascades: their nuts and file rows go, then GC frees
// objects no remaining file references — shared chunks survive.
func TestDeleteUserCascade(t *testing.T) {
	s := openTemp(t)
	alice := mustUser(t, s, "alice", RoleUser)
	bob := mustUser(t, s, "bob", RoleUser)

	if err := s.AddMachine("m-alice", "alice-laptop", "linux"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMachine("m-bob", "bob-laptop", "linux"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineOwner("m-alice", alice); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineOwner("m-bob", bob); err != nil {
		t.Fatal(err)
	}

	// alice's file references objA (hers alone) + objShared (bob too).
	objA := putObj(t, s, "aaaa")
	objShared := putObj(t, s, "ssss")
	putFile(t, s, "m-alice", "/home/alice/notes.txt", []string{objA, objShared})
	putFile(t, s, "m-bob", "/home/bob/notes.txt", []string{objShared})

	res, err := s.DeleteUser(alice)
	if err != nil {
		t.Fatal(err)
	}
	if res.Objects != 1 {
		t.Fatalf("GC freed %d objects, want 1 (only objA)", res.Objects)
	}

	// alice and her nut are gone.
	if _, err := s.GetUser(alice); err == nil {
		t.Fatal("alice still readable after delete")
	}
	if _, _, err := s.Machine("m-alice"); err == nil {
		t.Fatal("m-alice still readable after owner delete")
	}
	if n, _ := s.MachineCount(); n != 1 {
		t.Fatalf("MachineCount = %d, want 1", n)
	}

	// objA is freed; objShared survives (bob still references it).
	if s.Has(objA) {
		t.Fatal("objA survived GC but nothing references it")
	}
	if !s.Has(objShared) {
		t.Fatal("objShared was GC'd but bob's file still references it")
	}
	if _, err := s.Get(objShared); err != nil {
		t.Fatalf("objShared unreadable: %v", err)
	}

	// bob's file index is intact.
	rec, err := s.FileRecord("m-bob", "/home/bob/notes.txt")
	if err != nil || len(rec.Objects) != 1 || rec.Objects[0] != objShared {
		t.Fatalf("bob's FileRecord = %+v, err %v", rec, err)
	}
}

// Deleting a nut frees its exclusive objects but keeps chunks another
// nut still references — the dedup contract under delete.
func TestDeleteMachineSharedChunks(t *testing.T) {
	s := openTemp(t)
	if err := s.AddMachine("m1", "one", "linux"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMachine("m2", "two", "linux"); err != nil {
		t.Fatal(err)
	}

	objShared := putObj(t, s, "shared")
	objOnly1 := putObj(t, s, "only1")
	putFile(t, s, "m1", "/a.txt", []string{objShared, objOnly1})
	putFile(t, s, "m2", "/b.txt", []string{objShared})

	res, err := s.DeleteMachine("m1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Objects != 1 {
		t.Fatalf("GC freed %d objects, want 1 (only objOnly1)", res.Objects)
	}
	if s.Has(objOnly1) {
		t.Fatal("objOnly1 survived but only m1 referenced it")
	}
	if !s.Has(objShared) {
		t.Fatal("objShared was GC'd but m2 still references it")
	}

	// Deleting the last referent frees the shared chunk too.
	res, err = s.DeleteMachine("m2")
	if err != nil {
		t.Fatal(err)
	}
	if res.Objects != 1 || s.Has(objShared) {
		t.Fatalf("second delete freed %d objects / has=%v, want 1 / false", res.Objects, s.Has(objShared))
	}
	if n, _ := s.ObjectCount(); n != 0 {
		t.Fatalf("ObjectCount = %d, want 0", n)
	}
}

// GC also reclaims orphaned objects that no file ever referenced
// (e.g. an upload whose file row never landed).
func TestGCFreesOrphans(t *testing.T) {
	s := openTemp(t)
	orphan := putObj(t, s, "orphan")
	kept := putObj(t, s, "kept")
	putFile(t, s, "m1", "/k.txt", []string{kept})
	// m1 need not exist as a machine row for the files index to count.

	res, err := s.GC()
	if err != nil {
		t.Fatal(err)
	}
	if res.Objects != 1 || res.Bytes <= 0 {
		t.Fatalf("GC = %+v, want 1 object with bytes", res)
	}
	if s.Has(orphan) {
		t.Fatal("orphan survived GC")
	}
	if !s.Has(kept) {
		t.Fatal("kept object was GC'd")
	}
}
