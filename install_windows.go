package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	displayName  = "Vitastor Backup Agent"
	description  = "Backup các thư mục được phép trên máy này về console Vitastor Backup."
	restartDelay = 15 * time.Second
	resetPeriod  = 24 * 3600
	stopTimeout  = 90 * time.Second
	// The data folder holds the private key of the machine: only SYSTEM and administrators may open it.
	dataPermissions   = "O:BAG:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	publicPermissions = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;IU)"
	replacedPattern   = "replaced-*.exe"

	subsystemWindow, subsystemConsole = 2, 3

	runKey       = `SOFTWARE\Microsoft\Windows\CurrentVersion\Run`
	uninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\` + serviceName
)

// The service runs as LocalSystem, which VSS needs, but Windows removes every privilege not named here.
var servicePrivileges = []string{"SeBackupPrivilege", "SeChangeNotifyPrivilege", "SeImpersonatePrivilege"}

func programPath() string {
	return filepath.Join(knownFolder(windows.FOLDERID_ProgramFiles), "VitaAgent", "vita-agent.exe")
}

// windowPath is the same program marked as a windowed one, so that Windows opens no console for it.
func windowPath() string {
	return filepath.Join(filepath.Dir(programPath()), "VitastorBackupAgent.exe")
}

func shortcutPath() string {
	return filepath.Join(knownFolder(windows.FOLDERID_CommonPrograms), displayName+".lnk")
}

func install(s *setup) error {
	var emulated bool
	if err := windows.IsWow64Process(windows.CurrentProcess(), &emulated); err != nil {
		return err
	}
	if emulated {
		return errors.New("Máy này chạy Windows 64-bit. Tải bản agent 64-bit.")
	}
	if err := createDataFolder(s.stateDir); err != nil {
		return err
	}
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	installed, err := manager.OpenService(serviceName)
	if err != nil && !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return err
	}
	if installed != nil {
		if err := stopService(installed); err != nil {
			installed.Close()
			return err
		}
	}
	if err := copyPrograms(); err != nil {
		if installed != nil {
			err = errors.Join(err, installed.Start())
			installed.Close()
		}
		return err
	}
	if installed == nil {
		installed, err = manager.CreateService(serviceName, programPath(), mgr.Config{DisplayName: displayName, Description: description,
			StartType: mgr.StartAutomatic, DelayedAutoStart: true}, "run")
		if err != nil {
			return err
		}
	}
	defer installed.Close()
	if err := configureService(installed); err != nil {
		return err
	}
	if err := eventlog.InstallAsEventCreate(serviceName, eventlog.Info); err != nil && !strings.Contains(err.Error(), "already exists") {
		return err
	}
	if err := register(); err != nil {
		return err
	}
	s.say("Đã cài %s. Mở ứng dụng này trong Start menu, hoặc làm tiếp ở đây.", displayName)
	if _, err := os.Stat(filepath.Join(s.configDir, configFile)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return installed.Start()
}

func createDataFolder(name string) error {
	descriptor, err := windows.SecurityDescriptorFromString(dataPermissions)
	if err != nil {
		return err
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: descriptor}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	text, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	err = windows.CreateDirectory(text, &attributes)
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	return checkDataFolder(name)
}

// checkDataFolder refuses a folder that someone else made first: every user may create folders in ProgramData.
func checkDataFolder(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	found, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	expected, err := windows.SecurityDescriptorFromString(dataPermissions)
	if err != nil {
		return err
	}
	owner, _, err := found.Owner()
	if err != nil {
		return err
	}
	_, permissions, _ := strings.Cut(found.String(), "D:")
	_, wanted, _ := strings.Cut(expected.String(), "D:")
	if !info.IsDir() || !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) || strings.Replace(permissions, "PAI", "P", 1) != wanted {
		return fmt.Errorf("Thư mục %s không do bản cài đặt này tạo hoặc đã bị đổi quyền. Kiểm tra rồi xoá thư mục đó và cài lại", name)
	}
	return nil
}

func copyPrograms() error {
	folder := filepath.Dir(programPath())
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return err
	}
	source, err := os.Executable()
	if err != nil {
		return err
	}
	program, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	for target, subsystem := range map[string]uint16{programPath(): subsystemConsole, windowPath(): subsystemWindow} {
		if err := markSubsystem(program, subsystem); err != nil {
			return err
		}
		if err := replaceProgram(target, program); err != nil {
			return err
		}
	}
	// Those that still run stay until the next installation.
	old, _ := filepath.Glob(filepath.Join(folder, replacedPattern))
	for _, name := range old {
		os.Remove(name)
	}
	return nil
}

// markSubsystem sets the field of a Windows program that says whether it needs a console.
func markSubsystem(program []byte, subsystem uint16) error {
	const headerPointer, optionalHeader, field = 0x3c, 24, 68
	if len(program) < headerPointer+4 {
		return errors.New("file chương trình không hợp lệ")
	}
	header := int(binary.LittleEndian.Uint32(program[headerPointer:]))
	if len(program) < header+optionalHeader+field+2 || string(program[header:header+4]) != "PE\x00\x00" {
		return errors.New("file chương trình không hợp lệ")
	}
	binary.LittleEndian.PutUint16(program[header+optionalHeader+field:], subsystem)
	return nil
}

// replaceProgram works while the old program runs: Windows lets it be renamed, but not overwritten.
func replaceProgram(target string, program []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(target), "new-*.exe")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := errors.Join(writeAll(temp, program), temp.Sync(), temp.Close()); err != nil {
		return err
	}
	aside := strings.Replace(filepath.Join(filepath.Dir(target), replacedPattern), "*", rand.Text(), 1)
	moved := os.Rename(target, aside)
	if moved != nil && !errors.Is(moved, fs.ErrNotExist) {
		return moved
	}
	if err := os.Rename(temp.Name(), target); err != nil {
		if moved == nil {
			err = errors.Join(err, os.Rename(aside, target))
		}
		return err
	}
	return nil
}

// register puts the window in the Start menu, its icon near the clock at every sign-in, and the program in the
// list of installed apps.
func register() error {
	if err := createShortcut(shortcutPath(), windowPath()); err != nil {
		return fmt.Errorf("không tạo được mục trong Start menu: %w", err)
	}
	if err := setValues(runKey, map[string]string{serviceName: `"` + windowPath() + `" ui --tray`}); err != nil {
		return err
	}
	return setValues(uninstallKey, map[string]string{"DisplayName": displayName, "DisplayVersion": version, "Publisher": "Vitastor Backup",
		"DisplayIcon": windowPath(), "InstallLocation": filepath.Dir(programPath()), "UninstallString": `"` + windowPath() + `" ` + removeCommand})
}

func setValues(path string, values map[string]string) error {
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	for name, value := range values {
		if err := key.SetStringValue(name, value); err != nil {
			return err
		}
	}
	return nil
}

func unregister() error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	for _, err := range []error{key.DeleteValue(serviceName), registry.DeleteKey(registry.LOCAL_MACHINE, uninstallKey), os.Remove(shortcutPath())} {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func createShortcut(name, target string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := ole.CoInitializeEx(0, ole.COINIT_APARTMENTTHREADED); err == nil {
		defer ole.CoUninitialize()
	}
	shell, err := oleutil.CreateObject("WScript.Shell")
	if err != nil {
		return err
	}
	defer shell.Release()
	dispatch, err := shell.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		return err
	}
	defer dispatch.Release()
	made, err := oleutil.CallMethod(dispatch, "CreateShortcut", name)
	if err != nil {
		return err
	}
	link := made.ToIDispatch()
	defer link.Release()
	for field, value := range map[string]string{"TargetPath": target, "Arguments": "ui", "Description": description} {
		if _, err := oleutil.PutProperty(link, field, value); err != nil {
			return err
		}
	}
	_, err = oleutil.CallMethod(link, "Save")
	return err
}

func configureService(installed *mgr.Service) error {
	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: restartDelay}
	if err := installed.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, resetPeriod); err != nil {
		return err
	}
	if err := installed.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return err
	}
	names, err := windows.UTF16FromString(strings.Join(servicePrivileges, "\t") + "\t")
	if err != nil {
		return err
	}
	for i, unit := range names {
		if unit == '\t' {
			names[i] = 0
		}
	}
	required := struct{ names *uint16 }{&names[0]}
	return windows.ChangeServiceConfig2(installed.Handle, windows.SERVICE_CONFIG_REQUIRED_PRIVILEGES_INFO, (*byte)(unsafe.Pointer(&required)))
}

func stopService(installed *mgr.Service) error {
	state, err := installed.Query()
	if err != nil || state.State == svc.Stopped {
		return err
	}
	if state.State != svc.StopPending {
		if _, err := installed.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return err
		}
	}
	for deadline := time.Now().Add(stopTimeout); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if state, err := installed.Query(); err != nil || state.State == svc.Stopped {
			return err
		}
	}
	return fmt.Errorf("dịch vụ %s không dừng sau %.0f giây", serviceName, stopTimeout.Seconds())
}

func withService(work func(*mgr.Service) error) error {
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	installed, err := manager.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return errors.New("Máy chưa cài dịch vụ agent. Chạy lệnh cài đặt ở trang Hướng dẫn CLI trên console.")
	}
	if err != nil {
		return err
	}
	defer installed.Close()
	return work(installed)
}

func activate() error {
	return withService(func(installed *mgr.Service) error {
		if err := stopService(installed); err != nil {
			return err
		}
		return installed.Start()
	})
}

func nudge() error {
	return withService(func(installed *mgr.Service) error {
		_, err := installed.Control(pokeControl)
		return err
	})
}

// serviceState works for every user, so it opens the service with no more than the right to look.
func serviceState() string {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return serviceStopped
	}
	defer windows.CloseServiceHandle(manager)
	name, err := windows.UTF16PtrFromString(serviceName)
	if err != nil {
		return serviceMissing
	}
	installed, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return serviceMissing
	}
	if err != nil {
		return serviceStopped
	}
	defer windows.CloseServiceHandle(installed)
	var status windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(installed, &status); err != nil || status.CurrentState != windows.SERVICE_RUNNING {
		return serviceStopped
	}
	return serviceRunning
}

func installFromWindow(b *backend) error {
	return install(&setup{configDir: b.configDir, stateDir: b.stateDir, out: io.Discard})
}

func uninstall(s *setup) error {
	if err := withService(func(installed *mgr.Service) error {
		if err := stopService(installed); err != nil {
			return err
		}
		return installed.Delete()
	}); err != nil {
		return err
	}
	if err := errors.Join(eventlog.Remove(serviceName), unregister()); err != nil {
		return err
	}
	closeWindows()
	folder := filepath.Dir(programPath())
	if err := os.RemoveAll(folder); err != nil {
		if err := removeAtRestart(folder); err != nil {
			return err
		}
		s.say("Phần còn lại của %s được xoá khi máy khởi động lại.", folder)
	}
	s.say("Đã gỡ %s. Cấu hình và khoá của máy còn trong %s.", displayName, s.stateDir)
	s.say("Nếu không dùng lại, xoá thư mục đó.")
	return nil
}

func removeAtRestart(folder string) error {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if name := filepath.Join(folder, entry.Name()); entry.IsDir() {
			err = removeAtRestart(name)
		} else {
			err = deleteLater(name)
		}
		if err != nil {
			return err
		}
	}
	return deleteLater(folder)
}

func deleteLater(name string) error {
	text, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(text, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT)
}

// closeWindows ends the windows of this program in every session, but not the process that is asking.
func closeWindows() {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID == windows.GetCurrentProcessId() || entry.ProcessID == uint32(os.Getppid()) ||
			!strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), filepath.Base(windowPath())) {
			continue
		}
		process, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, entry.ProcessID)
		if err != nil {
			continue
		}
		name := make([]uint16, windows.MAX_LONG_PATH)
		size := uint32(len(name))
		if windows.QueryFullProcessImageName(process, 0, &name[0], &size) == nil && strings.EqualFold(windows.UTF16ToString(name[:size]), windowPath()) {
			windows.TerminateProcess(process, 0)
			windows.WaitForSingleObject(process, 5000)
		}
		windows.CloseHandle(process)
	}
}
