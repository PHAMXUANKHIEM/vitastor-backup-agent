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
	systemName     = "windows"
	pokeControl    = svc.Cmd(128)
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
	platformActions  = map[string]func(*backend) error{"/api/install": installFromWindow}
	appCommands      = map[string]func([]string) error{"ui": showUI, helperCommand: serveWindow, removeCommand: removeFromSettings}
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
			case pokeControl:
				h.service.poke()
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

// protect leaves private files alone: they inherit the permissions of the data folder, which install closes to
// users. A file for everyone can be read by whoever is signed in at the machine.
func protect(file *os.File, _ string, mode os.FileMode) error {
	if mode&0o004 == 0 {
		return nil
	}
	return setPermissions(file.Name(), publicPermissions)
}

func setPermissions(name, text string) error {
	descriptor, err := windows.SecurityDescriptorFromString(text)
	if err != nil {
		return err
	}
	permissions, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(name, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, permissions, nil)
}

func syncDirectory(string) error { return nil }

// closeToOthers matters because a backup holds no Windows permissions: what is restored inherits those of the folder.
func closeToOthers(folder string) error { return setPermissions(folder, dataPermissions) }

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

// startedFromDesktop is true after a double click: this process then has no console, or one that Windows opened
// for it alone. Session 0 has no desktop: a remote shell there gets the terminal interface.
func startedFromDesktop() bool {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil || session == 0 {
		return false
	}
	var process uint32
	list := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	count, _, _ := list.Call(uintptr(unsafe.Pointer(&process)), 1)
	return count < 2
}

// holdWindow keeps the message readable in a console window that closes with this process.
func holdWindow() {
	var mode uint32
	if windows.GetConsoleMode(windows.Stdin, &mode) == nil && startedFromDesktop() {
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
