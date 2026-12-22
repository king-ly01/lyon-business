//go:build windows

package permissions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// requirePrivateFile checks that a file the package wrote admits only its owner, the
// current user, SYSTEM and Administrators, and that its access list takes nothing from
// the directory. Mode bits do not exist here: os.Stat reports 0666 for every file.
func requirePrivateFile(t *testing.T, path string) {
	t.Helper()
	sd, dacl, protected := securityInfo(t, path)
	if !protected {
		t.Errorf("%s: access list takes from the directory, want it protected: %s", path, sd.String())
	}
	if others := othersAdmitted(dacl, trustedSIDs(t, sd)); len(others) != 0 {
		t.Errorf("%s: access list also admits %s: %s", path, strings.Join(others, ", "), sd.String())
	}
}

// requirePrivateDir checks that the config directory admits its owner and reports who
// else may enter. Mode bits do not exist here and the package changes no directory's
// access list, so a new directory keeps whatever its parent passes on.
func requirePrivateDir(t *testing.T, path string) {
	t.Helper()
	sd, dacl, _ := securityInfo(t, path)
	probe, err := os.CreateTemp(path, "probe-*")
	if err != nil {
		t.Fatalf("%s: owner cannot create a file in the config directory: %v", path, err)
	}
	name := probe.Name()
	probe.Close()
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if others := othersAdmitted(dacl, trustedSIDs(t, sd)); len(others) != 0 {
		t.Logf("%s also admits %s: %s", path, strings.Join(others, ", "), sd.String())
	}
}

// makeUnreadable adds an entry that denies the current user the content of path and
// restores the original list when the test ends. That is what os.Chmod(path, 0) does
// where mode bits exist; on Windows it only sets the read-only attribute, which stops
// nobody from reading. Only reading data is denied, so the owner can still change the
// list back and the test can remove the file.
func makeUnreadable(t *testing.T, path string) {
	t.Helper()
	_, dacl, protected := securityInfo(t, path)
	denyRead(t, path, dacl)
	t.Cleanup(func() {
		var info windows.SECURITY_INFORMATION = windows.DACL_SECURITY_INFORMATION
		if protected {
			info |= windows.PROTECTED_DACL_SECURITY_INFORMATION
		}
		if err := windows.SetNamedSecurityInfo(longPath(path), windows.SE_FILE_OBJECT, info, nil, nil, dacl, nil); err != nil {
			t.Errorf("%s: restore access list: %v", path, err)
		}
	})
}

// denyRead puts an entry that denies the current user the content of path in front of
// the entries in dacl.
func denyRead(t *testing.T, path string, dacl *windows.ACL) {
	t.Helper()
	deny := windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.FILE_READ_DATA,
		AccessMode:        windows.DENY_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeValue: windows.TrusteeValueFromSID(currentUserSID(t)),
		},
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{deny}, dacl)
	if err != nil {
		t.Fatalf("%s: build access list: %v", path, err)
	}
	if err := windows.SetNamedSecurityInfo(longPath(path), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatalf("%s: deny reading: %v", path, err)
	}
}

func permissionBypass(*testing.T) bool { return false }

// securityInfo reads the owner and access list of path; both are Go memory that needs
// no freeing. protected reports whether the list takes nothing from the directory.
func securityInfo(t *testing.T, path string) (sd *windows.SECURITY_DESCRIPTOR, dacl *windows.ACL, protected bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(longPath(path), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("%s: read access list: %v", path, err)
	}
	control, _, err := sd.Control()
	if err == nil {
		dacl, _, err = sd.DACL()
	}
	if err != nil || dacl == nil {
		t.Fatalf("%s: access list = %v, %v; want one", path, dacl, err)
	}
	return sd, dacl, control&windows.SE_DACL_PROTECTED != 0
}

// othersAdmitted lists the principals an access list lets in besides trusted: the
// owner, the current user, SYSTEM and Administrators. Deny entries let nobody in; an
// entry of a kind this does not know counts as admitting someone.
func othersAdmitted(dacl *windows.ACL, trusted []*windows.SID) []string {
	var others []string
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			others = append(others, "unreadable entry: "+err.Error())
			continue
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			others = append(others, fmt.Sprintf("entry of type %d", ace.Header.AceType))
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		known := false
		for _, t := range trusted {
			if sid.Equals(t) {
				known = true
				break
			}
		}
		if !known {
			others = append(others, sid.String())
		}
	}
	return others
}

// trustedSIDs lists who a private file may admit: the owner named in sd, the current
// user, SYSTEM and Administrators, which stand in for root.
func trustedSIDs(t *testing.T, sd *windows.SECURITY_DESCRIPTOR) []*windows.SID {
	t.Helper()
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatalf("read owner: %v", err)
	}
	return []*windows.SID{owner, currentUserSID(t), wellKnownSID(t, windows.WinLocalSystemSid), wellKnownSID(t, windows.WinBuiltinAdministratorsSid)}
}

func currentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	return user.User.Sid
}

func wellKnownSID(t *testing.T, kind windows.WELL_KNOWN_SID_TYPE) *windows.SID {
	t.Helper()
	sid, err := windows.CreateWellKnownSid(kind)
	if err != nil {
		t.Fatalf("well-known SID %d: %v", kind, err)
	}
	return sid
}

// TestWindowsPrivateFileIgnoresWideDirectory: a file written privately keeps an access
// list of its own in a directory that passes read access on to everyone, where a plain
// file inherits it, and the same holds for a path past MAX_PATH.
func TestWindowsPrivateFileIgnoresWideDirectory(t *testing.T) {
	dir := t.TempDir()
	_, dacl, _ := securityInfo(t, dir)
	wide, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.FILE_GENERIC_READ,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeValue: windows.TrusteeValueFromSID(wellKnownSID(t, windows.WinWorldSid)),
		},
	}}, dacl)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(longPath(dir), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, wide, nil); err != nil {
		t.Fatal(err)
	}

	plain := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sd, dacl, _ := securityInfo(t, plain)
	if others := othersAdmitted(dacl, trustedSIDs(t, sd)); len(others) == 0 {
		t.Fatal("setup: the directory does not pass its access list on to new files")
	}

	private := filepath.Join(dir, "private.json")
	if err := writePrivateFile(private, []byte(`{"rules":{}}`)); err != nil {
		t.Fatal(err)
	}
	requirePrivateFile(t, private)
	if data, err := os.ReadFile(private); err != nil || string(data) != `{"rules":{}}` {
		t.Fatalf("private file = %q, %v", data, err)
	}

	deep := dir
	for len(deep) < 300 {
		deep = filepath.Join(deep, "0123456789")
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	far := filepath.Join(deep, "permissions.json")
	if err := writePrivateFile(far, []byte(`{"rules":{}}`)); err != nil {
		t.Fatalf("write past MAX_PATH (%d characters): %v", len(far), err)
	}
	requirePrivateFile(t, far)
	if data, err := os.ReadFile(far); err != nil || string(data) != `{"rules":{}}` {
		t.Fatalf("file past MAX_PATH = %q, %v", data, err)
	}
}

func TestWindowsUnreadablePolicyDenied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"rules":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPolicyFile(path); err != nil {
		t.Fatalf("readable policy: %v", err)
	}
	makeUnreadable(t, path)
	if _, err := loadPolicyFile(path); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unreadable policy: %v, want os.ErrPermission", err)
	}
	if _, err := loadTrustFromPath(path); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unreadable trust list: %v, want os.ErrPermission", err)
	}
}
