package main

import "golang.org/x/sys/windows"

// os.Open uses backup semantics, which can bypass file ACLs in an elevated SSH session.
func dropBackupPrivileges() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES, &token); err != nil {
		return err
	}
	defer token.Close()
	for _, name := range []string{"SeBackupPrivilege", "SeRestorePrivilege"} {
		var change windows.Tokenprivileges
		change.PrivilegeCount = 1
		p := &change.Privileges[0]
		if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &p.Luid); err != nil {
			return err
		}
		p.Attributes = windows.SE_PRIVILEGE_REMOVED
		if err := windows.AdjustTokenPrivileges(token, false, &change, 0, nil, nil); err != nil && err != windows.ERROR_NOT_ALL_ASSIGNED {
			return err
		}
	}
	return nil
}
