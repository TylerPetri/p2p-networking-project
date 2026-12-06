package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsIdentityLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	first, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsIdentityReloadChild$")
	cmd.Env = append(os.Environ(), "P2P_IDENTITY_TEST_PATH="+path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("reopen in fresh process: %v: %s", err, out)
	}
	want := first.PeerID() + " " + first.SigningID()
	if !strings.HasPrefix(string(out), want+"\n") {
		t.Fatalf("fingerprints changed after process restart: %q", out)
	}
	t.Log("first creation and fresh-process Noise and signing fingerprints matched")
}

func TestWindowsIdentityReloadChild(t *testing.T) {
	path := os.Getenv("P2P_IDENTITY_TEST_PATH")
	if path == "" {
		t.Skip("invoked by lifecycle test")
	}
	id, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(id.PeerID(), id.SigningID())
}

func TestWindowsIdentityConcurrentCreation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "identity.json")
	const count = 8
	type outcome struct {
		id  *Identity
		err error
	}
	results := make(chan outcome, count)
	var workers sync.WaitGroup
	start := make(chan struct{})
	for range count {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			id, err := LoadOrCreateIdentity(path)
			results <- outcome{id, err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	winner, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.id.PeerID() != winner.PeerID() || result.id.SigningID() != winner.SigningID() {
			t.Fatal("concurrent creator returned different fingerprints")
		}
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected files after concurrent publication: %v: %v", files, err)
	}
	t.Log("eight concurrent callers returned the same Noise and signing fingerprints")
}

func TestWindowsIdentityRejectsBroadACLAndCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	if _, err := LoadOrCreateIdentity(path); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setACL := func(sddl string) {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
	}
	assertUnchanged := func(want string) {
		t.Helper()
		if _, err := LoadOrCreateIdentity(path); err == nil {
			t.Fatal("unsafe or corrupt identity accepted")
		}
		after, err := os.ReadFile(path)
		if err != nil || string(after) != want {
			t.Fatal("rejected identity was modified", err)
		}
	}
	private := "D:P(A;;FA;;;" + user.User.Sid.String() + ")"
	setACL(private + "(A;;FR;;;WD)")
	assertUnchanged(string(original))
	setACL(private)
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	assertUnchanged("corrupt")
	t.Log("Everyone-readable ACL and corrupt bytes rejected without replacement")
}

func TestWindowsIdentityRejectsReparsePoint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if _, err := LoadOrCreateIdentity(target); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlink privileges unavailable: %v", err)
	}
	if _, err := LoadOrCreateIdentity(path); err == nil {
		t.Fatal("symlink identity accepted")
	}
	t.Log("identity symlink rejected before reading")
}

func TestWindowsIdentityRejectsJunction(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "junction")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
		t.Fatalf("create junction fixture: %v: %s", err, out)
	}
	if _, err := LoadOrCreateIdentity(path); err == nil || !strings.Contains(err.Error(), "reparse points") {
		t.Fatalf("expected identity junction rejection, got %v", err)
	}
	t.Log("identity junction rejected before reading")
}
