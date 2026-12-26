package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
)

const (
	serviceName   = "VitastorBackupAgent"
	agentCommand  = `& "$env:ProgramFiles\VitaAgent\vita-agent.exe"`
	separatorName = "dấu ;"
	logCommand    = "Get-WinEvent -ProviderName " + serviceName + " -MaxEvents 20"
	platformUsage = `  vita-agent install                 cài hoặc nâng cấp dịch vụ Windows, rồi ghi danh
  vita-agent uninstall               gỡ dịch vụ, giữ lại cấu hình
`
	eventID        = 1
	stopWaitMillis = 60_000
	firstWindows11 = 22000
	workstation    = 1
)

var (
	dataDir          = filepath.Join(knownFolder(windows.FOLDERID_ProgramData), "VitastorBackupAgent")
	defaultConfigDir = dataDir
	defaultStateDir  = dataDir
	platformCommands = map[string]func(*setup) error{"install": install, "uninstall": uninstall}
)

func knownFolder(id *windows.KNOWNFOLDERID) string {
	folder, err := windows.KnownFolderPath(id, 0)
	if err != nil {
		panic(err)
	}
	return folder
}

func usualRoots() []string {
	drive := filepath.VolumeName(knownFolder(windows.FOLDERID_Windows))
	return []string{drive + `\Users`, drive + `\inetpub`}
}

// splitNames separates folders with ";" because Windows names often hold spaces.
func splitNames(line string) []string {
	var names []string
	for _, name := range strings.Split(line, ";") {
		if name = strings.Trim(name, ` "`); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// eventWriter sends the log of the service to the Windows event log.
type eventWriter struct{ log *eventlog.Log }

func (w eventWriter) Write(line []byte) (int, error) {
	return len(line), w.log.Info(eventID, strings.TrimSpace(string(line)))
}

type handler struct{ service *service }

func (h handler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- h.service.serve(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case err := <-ended:
			if err != nil {
				log.Print(err)
				return true, 1
			}
			return false, 0
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				status <- request.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: stopWaitMillis}
				cancel()
			}
		}
	}
}

func serve(s *service) error {
	if err := enableBackupPrivilege(); err != nil {
		log.Printf("Không bật được quyền đọc của dịch vụ backup: %v", err)
	}
	managed, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if !managed {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return s.serve(ctx)
	}
	events, err := eventlog.Open(serviceName)
	if err != nil {
		return err
	}
	defer events.Close()
	log.SetOutput(eventWriter{events})
	return svc.Run(serviceName, handler{s})
}

// enableBackupPrivilege lets this process read files whose permissions leave it out. It grants no write access.
func enableBackupPrivilege() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	name, err := windows.UTF16PtrFromString("SeBackupPrivilege")
	if err != nil {
		return err
	}
	wanted := windows.Tokenprivileges{PrivilegeCount: 1}
	if err := windows.LookupPrivilegeValue(nil, name, &wanted.Privileges[0].Luid); err != nil {
		return err
	}
	wanted.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	return windows.AdjustTokenPrivileges(token, false, &wanted, 0, nil, nil)
}

// protect leaves permissions alone: files inherit those of the data folder, which install closes to users.
func protect(*os.File, string, os.FileMode) error { return nil }

func syncDirectory(string) error { return nil }

// closeToOthers matters because a backup holds no Windows permissions: what is restored inherits those of the folder.
func closeToOthers(folder string) error {
	descriptor, err := windows.SecurityDescriptorFromString(dataPermissions)
	if err != nil {
		return err
	}
	permissions, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(folder, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, permissions, nil)
}

func freeSpace(folder string) (free uint64, err error) {
	name, err := windows.UTF16PtrFromString(folder)
	if err != nil {
		return 0, err
	}
	return free, windows.GetDiskFreeSpaceEx(name, &free, nil, nil)
}

func setOwner(*os.Root, string, metadata) error { return nil }

func setLinkTime(*os.Root, string, time.Time) error { return nil }

func asRoot() error {
	if windows.GetCurrentProcessToken().IsElevated() {
		return nil
	}
	return errors.New("Cần quyền quản trị. Mở PowerShell bằng Run as administrator rồi chạy lại lệnh.")
}

// holdWindow keeps the message readable when the program was started by a double click, which opens a
// console window for this process alone.
func holdWindow() {
	var process uint32
	list := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	if count, _, _ := list.Call(uintptr(unsafe.Pointer(&process)), 1); count == 1 {
		fmt.Fprint(os.Stderr, "Nhấn Enter để đóng.")
		bufio.NewReader(os.Stdin).ReadString('\n')
	}
}

func osName() string {
	release := windows.RtlGetVersion()
	name := "Windows"
	if key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		defer key.Close()
		if product, _, err := key.GetStringValue("ProductName"); err == nil {
			name = product
		}
	}
	// Windows 11 still calls itself Windows 10 in the registry.
	if release.BuildNumber >= firstWindows11 && release.ProductType == workstation {
		name = strings.Replace(name, "Windows 10", "Windows 11", 1)
	}
	return fmt.Sprintf("%s (%d.%d.%d, %d-bit)", name, release.MajorVersion, release.MinorVersion, release.BuildNumber,
		8*unsafe.Sizeof(uintptr(0)))
}
