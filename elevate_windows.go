package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	helperCommand = "serve-window"
	pipeFolder    = `\\.\pipe\VitastorBackupAgent-`
	helperStart   = 20 * time.Second
	helperAnswer  = 3 * time.Second
	helperIdle    = 5 * time.Minute

	seeMaskNoCloseProcess = 0x40
	seeMaskNoAsync        = 0x100
	errNeedsConsent       = "Bạn chưa đồng ý cấp quyền quản trị."
)

// front answers the window. The window itself has no administrator rights: until the person agrees to a Windows
// prompt it shows only what every user may see. After that a second process with those rights does the work.
type front struct {
	open    func(address string) error
	restart func() error

	mutex  sync.Mutex
	helper *helper
}

type helper struct {
	process windows.Handle
	proxy   http.Handler
	client  *http.Client
}

func (f *front) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/unlock", asked(func(context.Context, nothing) (any, error) { return nothing{}, f.unlock() }))
	mux.HandleFunc("POST /api/open", asked(func(_ context.Context, ask struct{ Address string }) (any, error) {
		target, err := url.Parse(ask.Address)
		if err != nil || target.Scheme != "https" && target.Scheme != "http" || target.Host == "" {
			return nil, errors.New("Địa chỉ console không hợp lệ.")
		}
		return nothing{}, f.open(target.String())
	}))
	mux.HandleFunc("POST /api/restart", asked(func(context.Context, nothing) (any, error) { return nothing{}, f.restart() }))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if h := f.current(); h != nil {
			h.proxy.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/state" {
			reply(w, http.StatusOK, publicState())
			return
		}
		reply(w, http.StatusLocked, map[string]string{"error": "Phần này cần quyền quản trị của máy."})
	})
	return mux
}

func publicState() *uiState {
	state := &uiState{System: systemName, Version: version, Locked: true, Service: serviceState(), Roots: []string{}}
	state.Installed = state.Service != serviceMissing
	link := &linkStatus{}
	if found, err := (&backend{stateDir: defaultStateDir}).read(linkFile, link); err == nil && found {
		state.Link = link
	}
	return state
}

func (f *front) current() *helper {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.helper != nil {
		if event, err := windows.WaitForSingleObject(f.helper.process, 0); err != nil || event == windows.WAIT_OBJECT_0 {
			windows.CloseHandle(f.helper.process)
			f.helper = nil
		}
	}
	return f.helper
}

// lock gives the administrator rights back once the window is closed, unless a restore or an update still runs.
func (f *front) lock() {
	h := f.current()
	if h == nil {
		return
	}
	answer, err := h.client.Post("http://window/lock", "application/json", http.NoBody)
	if err == nil {
		answer.Body.Close()
	}
}

func (f *front) unlock() error {
	if f.current() != nil {
		return nil
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		f.mutex.Lock()
		defer f.mutex.Unlock()
		f.helper = &helper{process: windows.CurrentProcess(), proxy: newBackend(defaultConfigDir, defaultStateDir).routes(), client: http.DefaultClient}
		return nil
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	name := rand.Text()
	process, err := runElevated(helperCommand + " --pipe " + name + " --user " + user.User.Sid.String() +
		" --parent " + strconv.Itoa(os.Getpid()))
	if err != nil {
		return err
	}
	started, err := connectHelper(name, process)
	if err != nil {
		windows.CloseHandle(process)
		return err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.helper = started
	return nil
}

func connectHelper(name string, process windows.Handle) (*helper, error) {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return winio.DialPipeContext(ctx, pipeFolder+name)
	}
	transport := &http.Transport{DialContext: dial}
	client := &http.Client{Transport: transport, Timeout: helperAnswer}
	for deadline := time.Now().Add(helperStart); ; time.Sleep(100 * time.Millisecond) {
		answer, err := client.Get("http://window/api/state")
		if err == nil {
			answer.Body.Close()
			break
		}
		if event, _ := windows.WaitForSingleObject(process, 0); event == windows.WAIT_OBJECT_0 || time.Now().After(deadline) {
			return nil, errors.New("Không khởi động được phần chạy bằng quyền quản trị.")
		}
	}
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(&url.URL{Scheme: "http", Host: "window"})
	}}
	return &helper{process: process, proxy: proxy, client: client}, nil
}

type shellExecuteInfo struct {
	size       uint32
	mask       uint32
	window     windows.HWND
	verb       *uint16
	file       *uint16
	parameters *uint16
	directory  *uint16
	show       int32
	instance   windows.Handle
	list       uintptr
	class      *uint16
	classKey   windows.Handle
	hotKey     uint32
	icon       windows.Handle
	process    windows.Handle
}

func runElevated(arguments string) (windows.Handle, error) {
	program, err := os.Executable()
	if err != nil {
		return 0, err
	}
	info := shellExecuteInfo{mask: seeMaskNoCloseProcess | seeMaskNoAsync, verb: windows.StringToUTF16Ptr("runas"),
		file: windows.StringToUTF16Ptr(program), parameters: windows.StringToUTF16Ptr(arguments), show: windows.SW_HIDE}
	info.size = uint32(unsafe.Sizeof(info))
	if done, _, err := shell32.NewProc("ShellExecuteExW").Call(uintptr(unsafe.Pointer(&info))); done == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return 0, errors.New(errNeedsConsent)
		}
		return 0, err
	}
	return info.process, nil
}

// serveWindow is the process with administrator rights. Only the account that opened the window and administrators
// can reach its pipe, and it ends with the window.
func serveWindow(args []string) error {
	flags := flag.NewFlagSet(helperCommand, flag.ContinueOnError)
	name := flags.String("pipe", "", "")
	user := flags.String("user", "", "")
	parent := flags.Uint("parent", 0, "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := asRoot(); err != nil {
		return err
	}
	if _, err := windows.StringToSid(*user); err != nil {
		return err
	}
	window, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(*parent))
	if err != nil {
		return err
	}
	listener, err := winio.ListenPipe(pipeFolder+*name, &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GRGW;;;" + *user + ")S:(ML;;NW;;;ME)"})
	if err != nil {
		return err
	}
	b := newBackend(defaultConfigDir, defaultStateDir)
	touched, closed := make(chan struct{}, 1), make(chan struct{}, 1)
	api := b.routes()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /lock", func(http.ResponseWriter, *http.Request) { closed <- struct{}{} })
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		select {
		case touched <- struct{}{}:
		default:
		}
		api.ServeHTTP(w, r)
	})
	server := webServer(mux)
	go server.Serve(listener)
	go func() {
		windows.WaitForSingleObject(window, windows.INFINITE)
		closed <- struct{}{}
	}()
	for waiting := true; waiting; {
		select {
		case <-touched:
		case <-closed:
			waiting = false
		case <-time.After(helperIdle):
			waiting = b.working()
		}
	}
	b.busy.Wait()
	return server.Close()
}
