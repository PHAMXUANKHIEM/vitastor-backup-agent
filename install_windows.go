package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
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
	dataPermissions = "O:BAG:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
)

// The service runs as LocalSystem, which VSS needs, but Windows removes every privilege not named here.
var servicePrivileges = []string{"SeBackupPrivilege", "SeChangeNotifyPrivilege", "SeImpersonatePrivilege"}

func programPath() string {
	return filepath.Join(knownFolder(windows.FOLDERID_ProgramFiles), "VitaAgent", "vita-agent.exe")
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
	if err := copyProgram(programPath()); err != nil {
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
	s.say("Đã cài dịch vụ %s.", displayName)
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

func copyProgram(target string) error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(program, target) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	source, err := os.Open(program)
	if err != nil {
		return err
	}
	defer source.Close()
	temp, err := os.CreateTemp(filepath.Dir(target), "new-*.exe")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = io.Copy(temp, source)
	if err := errors.Join(err, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), target)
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

func uninstall(s *setup) error {
	if err := withService(func(installed *mgr.Service) error {
		if err := stopService(installed); err != nil {
			return err
		}
		return installed.Delete()
	}); err != nil {
		return err
	}
	if err := eventlog.Remove(serviceName); err != nil {
		return err
	}
	s.say("Đã gỡ dịch vụ. Cấu hình và khoá của máy còn trong %s.", s.stateDir)
	s.say("Nếu không dùng lại, xoá thư mục đó và %s.", filepath.Dir(programPath()))
	return nil
}
