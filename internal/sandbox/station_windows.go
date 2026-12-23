package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Only the disposable worker may switch window stations: the selection is process-wide.
func privateDesktop(sid *windows.SID, job windows.Handle) (*uint16, func(), error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;" + sid.String() + ")S:(ML;;NW;;;LW)")
	if err != nil {
		return nil, nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd, Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{}))}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, nil, err
	}
	name := "Lyon Business" + hex.EncodeToString(nonce[:])
	stationName, _ := windows.UTF16PtrFromString(name)
	desktopName, _ := windows.UTF16PtrFromString("Trial")
	api := windows.NewLazySystemDLL("user32.dll")
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, nil, err
	}
	admin, err := windows.Token(0).IsMember(admins)
	if err != nil {
		return nil, nil, fmt.Errorf("check station access: %w", err)
	}
	if !admin {
		// A desktop alone shares station resources. Block all eight job UI operations
		// (including both clipboard directions) before any process joins the job.
		limits := uint32(0xff)
		ok, err := callProc(procSetInformationJobObject, uintptr(job), windows.JobObjectBasicUIRestrictions, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits))
		runtime.KeepAlive(&limits)
		if ok == 0 {
			return nil, nil, fmt.Errorf("set private desktop job limits: %v", err)
		}
		desk, _, err := api.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(stationName)), 0, 0, 0, 0xF01FF, uintptr(unsafe.Pointer(&sa)))
		runtime.KeepAlive(sd)
		if desk == 0 {
			return nil, nil, fmt.Errorf("create restricted private desktop: %w", err)
		}
		return stationName, func() { api.NewProc("CloseDesktop").Call(desk) }, nil
	}
	old, _, err := api.NewProc("GetProcessWindowStation").Call()
	if old == 0 {
		return nil, nil, fmt.Errorf("cannot identify current window station")
	}
	station, _, err := api.NewProc("CreateWindowStationW").Call(uintptr(unsafe.Pointer(stationName)), 0, windows.MAXIMUM_ALLOWED, uintptr(unsafe.Pointer(&sa)))
	if station == 0 {
		return nil, nil, fmt.Errorf("create private station: %w", err)
	}
	var desktop uintptr
	closeObjects := func() {
		if desktop != 0 {
			api.NewProc("CloseDesktop").Call(desktop)
		}
		api.NewProc("CloseWindowStation").Call(station)
	}
	selectStation := api.NewProc("SetProcessWindowStation")
	if ok, _, err := selectStation.Call(station); ok == 0 {
		closeObjects()
		return nil, nil, fmt.Errorf("select private station: %w", err)
	}
	desktop, _, err = api.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(desktopName)), 0, 0, 0, 0xF01FF, uintptr(unsafe.Pointer(&sa)))
	runtime.KeepAlive(sd)
	if ok, _, restoreErr := selectStation.Call(old); ok == 0 {
		closeObjects()
		return nil, nil, fmt.Errorf("restore previous station: %w", restoreErr)
	}
	if desktop == 0 {
		closeObjects()
		return nil, nil, fmt.Errorf("create private desktop: %w", err)
	}
	path, _ := windows.UTF16PtrFromString(name + `\Trial`)
	return path, closeObjects, nil
}
