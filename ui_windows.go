package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"
	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	removeCommand = "remove"
	windowClass   = "VitastorBackupAgentWindow"
	instanceName  = `Local\VitastorBackupAgentWindow`
	runtimePage   = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"

	windowWidth, windowHeight = 980, 700
	leastWidth, leastHeight   = 720, 520
	standardDPI               = 96

	appIcon, alertIcon = 1, 2
	trayPoll           = 10_000

	wmDestroy    = 0x0002
	wmMove       = 0x0003
	wmSize       = 0x0005
	wmSetFocus   = 0x0007
	wmClose      = 0x0010
	wmMinMaxInfo = 0x0024
	wmSetIcon    = 0x0080
	wmCommand    = 0x0111
	wmTimer      = 0x0113
	wmDPIChanged = 0x02E0
	wmTray       = 0x8001
	wmShow       = 0x8002
	wmQuit       = 0x8003

	mouseLeftUp, mouseRightUp, balloonClick = 0x0202, 0x0205, 0x0405

	menuOpen, menuQuit = 1, 2

	answerYes = 6
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	dwmapi   = windows.NewLazySystemDLL("dwmapi.dll")
	ole32    = windows.NewLazySystemDLL("ole32.dll")
)

type point struct{ x, y int32 }

type rect struct{ left, top, right, bottom int32 }

type message struct {
	window windows.HWND
	id     uint32
	first  uintptr
	second uintptr
	time   uint32
	at     point
	extra  uint32
}

type windowClassInfo struct {
	size, style            uint32
	procedure              uintptr
	classExtra, wndExtra   int32
	instance, icon, cursor windows.Handle
	background             windows.Handle
	menu, name             *uint16
	smallIcon              windows.Handle
}

type notifyIcon struct {
	size        uint32
	window      windows.HWND
	id, flags   uint32
	callback    uint32
	icon        windows.Handle
	tip         [128]uint16
	state, mask uint32
	info        [256]uint16
	version     uint32
	title       [64]uint16
	infoFlags   uint32
	guid        windows.GUID
	balloon     windows.Handle
}

type app struct {
	handle    windows.HWND
	view      *edge.Chromium
	front     *front
	address   string
	installed bool // whether this process runs the installed program, not a downloaded file
	taskbar   uint32
	icon      notifyIcon
	last      string
	told      bool
	opening   bool
}

// current is the only window of this process: Windows calls a plain function for its messages.
var current *app

func text(value string) *uint16 {
	found, err := windows.UTF16PtrFromString(value)
	if err != nil {
		return new(uint16)
	}
	return found
}

func tell(content string, flags uint32) int32 {
	answer, _ := windows.MessageBox(0, text(content), text(displayName), flags|windows.MB_SETFOREGROUND)
	return answer
}

func showUI(args []string) error {
	kernel32.NewProc("FreeConsole").Call()
	if err := runWindow(args); err != nil {
		tell(err.Error(), windows.MB_ICONERROR)
		os.Exit(1)
	}
	return nil
}

func runWindow(args []string) error {
	runtime.LockOSThread()
	flags := flag.NewFlagSet("ui", flag.ContinueOnError)
	hidden := flags.Bool("tray", false, "")
	after := flags.Uint("after", 0, "")
	if err := flags.Parse(args); err != nil {
		return errors.New(usage)
	}
	if *hidden && !administrator() {
		return nil
	}
	if *after != 0 {
		if process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(*after)); err == nil {
			windows.WaitForSingleObject(process, 15_000)
			windows.CloseHandle(process)
		}
	}
	// CreateMutex reports the first process of this session through its error.
	if _, err := windows.CreateMutex(nil, false, text(instanceName)); errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if !*hidden {
			showOther()
		}
		return nil
	} else if err != nil {
		return err
	}
	ole32.NewProc("CoInitializeEx").Call(0, windows.COINIT_APARTMENTTHREADED)
	program, err := os.Executable()
	if err != nil {
		return err
	}
	a := &app{installed: strings.EqualFold(program, windowPath())}
	a.front = &front{open: openInBrowser, restart: a.restart}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	page := newWeb(a.front.routes())
	a.address = page.address(listener)
	go webServer(page).Serve(listener)
	current = a
	if err := a.create(); err != nil {
		return err
	}
	if !*hidden {
		a.show()
	}
	for {
		var next message
		got, _, err := user32.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&next)), 0, 0, 0)
		switch int32(got) {
		case -1:
			return err
		case 0:
			return nil
		}
		user32.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&next)))
		user32.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&next)))
	}
}

// administrator says whether this account can approve the Windows prompt itself.
func administrator() bool {
	token := windows.GetCurrentProcessToken()
	if token.IsElevated() {
		return true
	}
	linked, err := token.GetLinkedToken()
	if err != nil {
		return false
	}
	defer linked.Close()
	return linked.IsElevated()
}

func showOther() {
	found, _, _ := user32.NewProc("FindWindowW").Call(uintptr(unsafe.Pointer(text(windowClass))), 0)
	if found == 0 {
		return
	}
	var process uint32
	windows.GetWindowThreadProcessId(windows.HWND(found), &process)
	user32.NewProc("AllowSetForegroundWindow").Call(uintptr(process))
	user32.NewProc("PostMessageW").Call(found, wmShow, 0, 0)
}

func openInBrowser(address string) error {
	return windows.ShellExecute(0, text("open"), text(address), nil, nil, windows.SW_SHOWNORMAL)
}

func resourceIcon(id, metric uintptr) windows.Handle {
	module, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	side, _, _ := user32.NewProc("GetSystemMetrics").Call(metric)
	const image, shared = 1, 0x8000
	icon, _, _ := user32.NewProc("LoadImageW").Call(module, id, image, side, side, shared)
	return windows.Handle(icon)
}

func (a *app) create() error {
	module, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	const largeIcon, smallIcon, arrow = 11, 49, 32512
	cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, arrow)
	class := windowClassInfo{procedure: syscall.NewCallback(windowProcedure), instance: windows.Handle(module), icon: resourceIcon(appIcon, largeIcon),
		smallIcon: resourceIcon(appIcon, smallIcon), cursor: windows.Handle(cursor), name: text(windowClass)}
	class.size = uint32(unsafe.Sizeof(class))
	if made, _, err := user32.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&class))); made == 0 {
		return err
	}
	const overlapped, useDefault = 0x00CF0000, 0x80000000
	scale := systemScale()
	made, _, err := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(text(windowClass))), uintptr(unsafe.Pointer(text(displayName))),
		overlapped, useDefault, useDefault, uintptr(windowWidth*scale/standardDPI), uintptr(windowHeight*scale/standardDPI), 0, 0, module, 0)
	if made == 0 {
		return err
	}
	a.handle = windows.HWND(made)
	// Without this an elevated window ignores both a second start of the program and a restarted taskbar.
	allow := func(id uint32) { user32.NewProc("ChangeWindowMessageFilterEx").Call(made, uintptr(id), 1, 0) }
	a.matchTheme()
	registered, _, _ := user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(text("TaskbarCreated"))))
	a.taskbar = uint32(registered)
	allow(wmShow)
	allow(a.taskbar)
	if a.installed {
		a.addIcon()
		user32.NewProc("SetTimer").Call(uintptr(a.handle), 1, trayPoll, 0)
	}
	return nil
}

func systemScale() int {
	if procedure := user32.NewProc("GetDpiForSystem"); procedure.Find() == nil {
		found, _, _ := procedure.Call()
		return int(found)
	}
	return standardDPI
}

// matchTheme gives the title bar the dark colours the page takes from the same Windows setting.
func (a *app) matchTheme() {
	key, err := registry.OpenKey(registry.CURRENT_USER, `SOFTWARE\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return
	}
	defer key.Close()
	light, _, err := key.GetIntegerValue("AppsUseLightTheme")
	if err != nil || light != 0 || dwmapi.NewProc("DwmSetWindowAttribute").Find() != nil {
		return
	}
	const immersiveDark = 20
	dark := int32(1)
	dwmapi.NewProc("DwmSetWindowAttribute").Call(uintptr(a.handle), immersiveDark, uintptr(unsafe.Pointer(&dark)), unsafe.Sizeof(dark))
}

func windowProcedure(window windows.HWND, id uint32, first, second uintptr) uintptr {
	if a := current; a != nil && a.handle == window {
		if answer, handled := a.handleMessage(id, first, second); handled {
			return answer
		}
	}
	answer, _, _ := user32.NewProc("DefWindowProcW").Call(uintptr(window), uintptr(id), first, second)
	return answer
}

func (a *app) handleMessage(id uint32, first, second uintptr) (uintptr, bool) {
	switch id {
	case wmShow:
		a.show()
	case wmClose:
		a.hide()
	case wmQuit:
		a.quit()
	case wmDestroy:
		user32.NewProc("PostQuitMessage").Call(0)
	case wmSetFocus:
		a.focus()
	case wmSize:
		if a.view != nil {
			a.view.Resize()
		}
		return 0, false
	case wmMove:
		if a.view != nil {
			a.view.NotifyParentWindowPositionChanged()
		}
		return 0, false
	case wmDPIChanged:
		wanted := *(**rect)(unsafe.Pointer(&second))
		const noOrder, noActivate = 0x4, 0x10
		user32.NewProc("SetWindowPos").Call(uintptr(a.handle), 0, uintptr(wanted.left), uintptr(wanted.top),
			uintptr(wanted.right-wanted.left), uintptr(wanted.bottom-wanted.top), noOrder|noActivate)
	case wmMinMaxInfo:
		limits := *(**[5]point)(unsafe.Pointer(&second))
		scale := systemScale()
		limits[3] = point{int32(leastWidth * scale / standardDPI), int32(leastHeight * scale / standardDPI)}
	case wmTimer:
		a.refresh()
	case wmTray:
		switch uint32(second) & 0xffff {
		case mouseLeftUp, balloonClick:
			a.show()
		case mouseRightUp:
			a.menu()
		}
	case wmCommand:
		switch first & 0xffff {
		case menuOpen:
			a.show()
		case menuQuit:
			a.quit()
		}
	case a.taskbar:
		if a.installed {
			a.addIcon()
		}
	default:
		return 0, false
	}
	return 0, true
}

func (a *app) show() {
	if a.opening {
		return
	}
	if a.view == nil {
		installed, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString("")
		if err != nil || installed == "" {
			a.showWithoutRuntime()
			return
		}
	}
	const restore = 9
	user32.NewProc("ShowWindow").Call(uintptr(a.handle), restore)
	user32.NewProc("SetForegroundWindow").Call(uintptr(a.handle))
	if a.view == nil {
		a.embed()
	} else {
		a.view.Show()
	}
	a.focus()
}

// focus passes the keyboard on to the page. The library's own Focus ends the program when Windows refuses.
func (a *app) focus() {
	if a.view != nil && a.view.GetController() != nil {
		a.view.GetController().MoveFocus(edge.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
	}
}

func (a *app) embed() {
	a.opening = true
	defer func() { a.opening = false }()
	view := edge.NewChromium()
	view.DataPath = profileFolder("WebView2")
	view.SetErrorCallback(func(err error) {
		tell("Không mở được cửa sổ: "+err.Error(), windows.MB_ICONERROR)
		os.Exit(1)
	})
	view.Embed(uintptr(a.handle))
	a.view = view
	// The library turns this off, and the page would keep its size on a monitor with another scale.
	if controller := view.GetController().GetICoreWebView2Controller3(); controller != nil {
		controller.PutShouldDetectMonitorScaleChanges(true)
	}
	if settings, err := view.GetSettings(); err == nil {
		settings.PutAreDevToolsEnabled(false)
		settings.PutIsStatusBarEnabled(false)
		settings.PutAreHostObjectsAllowed(false)
	}
	view.Resize()
	view.Navigate(a.address)
}

func profileFolder(name string) string {
	return filepath.Join(knownFolder(windows.FOLDERID_LocalAppData), serviceName, name)
}

// showWithoutRuntime uses the window mode of Edge on a machine without the WebView2 runtime, such as many servers.
func (a *app) showWithoutRuntime() {
	if program := edgeProgram(); program != "" {
		browser := exec.Command(program, "--app="+a.address, "--user-data-dir="+profileFolder("Edge"), "--no-first-run",
			fmt.Sprintf("--window-size=%d,%d", windowWidth, windowHeight))
		if err := browser.Start(); err == nil {
			go func() {
				browser.Wait()
				user32.NewProc("PostMessageW").Call(uintptr(a.handle), wmClose, 0, 0)
			}()
			return
		}
	}
	if tell("Máy này chưa có Microsoft Edge hoặc WebView2 để hiện cửa sổ. Mở trang tải WebView2 của Microsoft?",
		windows.MB_ICONINFORMATION|windows.MB_YESNO) == answerYes {
		if err := openInBrowser(runtimePage); err != nil {
			tell(err.Error(), windows.MB_ICONERROR)
		}
	}
	if !a.installed {
		a.quit()
	}
}

func edgeProgram() string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\msedge.exe`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	program, _, err := key.GetStringValue("")
	if err != nil {
		return ""
	}
	return program
}

// hide leaves the icon near the clock. A downloaded file has none, so it hands over to the installed program.
func (a *app) hide() {
	if a.view != nil {
		a.view.Hide()
	}
	const hide = 0
	user32.NewProc("ShowWindow").Call(uintptr(a.handle), hide)
	go a.front.lock()
	if !a.installed {
		if serviceState() != serviceMissing {
			exec.Command(windowPath(), "ui", "--tray", "--after", strconv.Itoa(os.Getpid())).Start()
		}
		a.quit()
		return
	}
	if !a.told {
		a.told = true
		a.notify("Ứng dụng vẫn ở khay hệ thống", "Backup chạy nền kể cả khi đóng cửa sổ này.", false)
	}
}

func (a *app) restart() error {
	if err := exec.Command(windowPath(), "ui", "--after", strconv.Itoa(os.Getpid())).Start(); err != nil {
		return err
	}
	time.AfterFunc(300*time.Millisecond, func() { user32.NewProc("PostMessageW").Call(uintptr(a.handle), wmQuit, 0, 0) })
	return nil
}

func (a *app) quit() {
	if a.installed {
		a.iconCall(2)
	}
	if a.opening {
		os.Exit(0)
	}
	user32.NewProc("DestroyWindow").Call(uintptr(a.handle))
}

func (a *app) iconCall(action uintptr) {
	a.icon.size = uint32(unsafe.Sizeof(a.icon))
	a.icon.window, a.icon.id = a.handle, 1
	shell32.NewProc("Shell_NotifyIconW").Call(action, uintptr(unsafe.Pointer(&a.icon)))
}

func (a *app) addIcon() {
	const byMessage, byIcon, byTip = 1, 2, 4
	a.icon = notifyIcon{flags: byMessage | byIcon | byTip, callback: wmTray}
	a.describe(publicState())
	a.iconCall(0)
}

func (a *app) describe(state *uiState) {
	const smallIcon = 49
	status, alert := trayText(state)
	id := uintptr(appIcon)
	if alert {
		id = alertIcon
	}
	a.icon.icon = resourceIcon(id, smallIcon)
	a.icon.tip = [128]uint16{}
	copy(a.icon.tip[:127], windows.StringToUTF16("Vitastor Backup: "+status))
}

func trayText(state *uiState) (string, bool) {
	link := state.Link
	switch {
	case state.Service != serviceRunning:
		return "dịch vụ đang dừng", true
	case link == nil:
		return "chưa thiết lập xong", true
	case link.State == stateRefused:
		return "console từ chối máy này", true
	case link.State == stateRunning:
		return "đang backup", false
	case !link.Connected && link.Error != "":
		return "không kết nối được console", true
	case link.State == stateFailed:
		return "lượt backup gần nhất bị lỗi", true
	case link.State == stateComplete:
		return "backup xong lúc " + link.At.Local().Format(clockLayout), false
	}
	return "chưa có bản backup nào", false
}

func (a *app) refresh() {
	state := publicState()
	a.describe(state)
	a.iconCall(1)
	now := ""
	if state.Link != nil {
		now = state.Link.State
	}
	if a.last != "" && a.last != now && (now == stateFailed || now == stateRefused) {
		status, _ := trayText(state)
		a.notify("Backup cần được kiểm tra", "Trạng thái: "+status+".", true)
	}
	a.last = now
}

func (a *app) notify(title, content string, alert bool) {
	const byInfo, information, warning = 0x10, 1, 2
	a.icon.flags |= byInfo
	a.icon.infoFlags = information
	if alert {
		a.icon.infoFlags = warning
	}
	a.icon.title, a.icon.info = [64]uint16{}, [256]uint16{}
	copy(a.icon.title[:63], windows.StringToUTF16(title))
	copy(a.icon.info[:255], windows.StringToUTF16(content))
	a.iconCall(1)
	a.icon.flags &^= byInfo
}

func (a *app) menu() {
	menu, _, _ := user32.NewProc("CreatePopupMenu").Call()
	defer user32.NewProc("DestroyMenu").Call(menu)
	add := user32.NewProc("AppendMenuW")
	add.Call(menu, 0, menuOpen, uintptr(unsafe.Pointer(text("Mở "+displayName))))
	add.Call(menu, 0, menuQuit, uintptr(unsafe.Pointer(text("Thoát ứng dụng, backup vẫn chạy"))))
	user32.NewProc("SetMenuDefaultItem").Call(menu, menuOpen, 0)
	var at point
	user32.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&at)))
	// Without this the menu stays open when the person clicks somewhere else.
	user32.NewProc("SetForegroundWindow").Call(uintptr(a.handle))
	const rightAlign, bottomAlign = 0x8, 0x20
	user32.NewProc("TrackPopupMenu").Call(menu, rightAlign|bottomAlign, uintptr(at.x), uintptr(at.y), 0, uintptr(a.handle), 0)
}

func removeFromSettings([]string) error {
	if tell("Gỡ "+displayName+" khỏi máy này? Máy sẽ ngừng backup. Các bản backup trên console vẫn được giữ.",
		windows.MB_ICONWARNING|windows.MB_YESNO|windows.MB_DEFBUTTON2) != answerYes {
		return nil
	}
	process, err := runElevated("uninstall")
	if err != nil {
		tell(err.Error(), windows.MB_ICONERROR)
		return nil
	}
	defer windows.CloseHandle(process)
	windows.WaitForSingleObject(process, windows.INFINITE)
	if serviceState() == serviceMissing {
		tell("Đã gỡ. Cấu hình và khoá của máy còn trong "+dataDir+".", windows.MB_ICONINFORMATION)
	} else {
		tell("Chưa gỡ được. Chạy bằng quyền quản trị: vita-agent uninstall", windows.MB_ICONERROR)
	}
	return nil
}

func topFolders() []folder {
	found := []folder{}
	present, err := windows.GetLogicalDrives()
	if err != nil {
		return found
	}
	for letter := range 26 {
		if present&(1<<letter) == 0 {
			continue
		}
		path := string(rune('A'+letter)) + `:\`
		if kind := windows.GetDriveType(text(path)); kind == windows.DRIVE_FIXED || kind == windows.DRIVE_REMOVABLE {
			found = append(found, folder{path[:2], path})
		}
	}
	return found
}
