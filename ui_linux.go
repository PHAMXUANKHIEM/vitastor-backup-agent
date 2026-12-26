package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	defaultPort = 18780
	idleLimit   = 10 * time.Minute
	resumeName  = "VITA_AGENT_UI_RESUME"
	program     = "/usr/bin/vita-agent"
)

var openPattern = regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+` + openPath + `\S+`)

func showUI(args []string) error {
	flags := flag.NewFlagSet("ui", flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	port := flags.Int("port", defaultPort, "")
	desktop := flags.Bool("desktop", false, "")
	configDir := flags.String("config-dir", defaultConfigDir, "")
	stateDir := flags.String("state-dir", defaultStateDir, "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return errors.New(usage)
	}
	if os.Geteuid() != 0 {
		return openAsAdministrator(args, *desktop)
	}
	b := newBackend(*configDir, *stateDir)
	page := newWeb(b.routes())
	listener, err := resume(page)
	if err != nil {
		return err
	}
	if listener == nil {
		if listener, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port)); errors.Is(err, syscall.EADDRINUSE) && *port == defaultPort {
			listener, err = net.Listen("tcp4", "127.0.0.1:0")
		}
		if err != nil {
			return err
		}
		used := listener.Addr().(*net.TCPAddr).Port
		fmt.Printf("Mở đường dẫn này trong trình duyệt trên máy này:\n\n  %s\n\n", page.address(listener))
		fmt.Printf("Từ máy khác, chạy trước lệnh: ssh -L %d:127.0.0.1:%d TÀI-KHOẢN@MÁY-NÀY\n", used, used)
		fmt.Println("Nhấn Ctrl+C để đóng giao diện. Backup vẫn chạy.")
	}
	page.touched.Store(time.Now().UnixNano())
	server := webServer(page)
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(&localListener{Listener: listener, allowed: administrators()}) }()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	updated := false
	for !updated {
		select {
		case err := <-ended:
			return err
		case <-ctx.Done():
			b.stopRestore(ctx, nothing{})
			if b.working() {
				fmt.Println("Đang chờ việc cập nhật xong.")
			}
			b.busy.Wait()
			return server.Close()
		case <-time.After(time.Second):
		}
		if page.idle() > idleLimit && !b.working() {
			fmt.Println("Đã đóng giao diện vì không còn ai dùng.")
			return server.Close()
		}
		state, err := b.state()
		updated = err == nil && state.Job != nil && state.Job.Kind == "update" && state.Job.State == jobDone
	}
	// The page has to see the result before the new version of this program answers it.
	time.Sleep(3 * time.Second)
	return restart(listener, page, args)
}

func openAsAdministrator(args []string, desktop bool) error {
	tool := "sudo"
	if desktop {
		tool = "pkexec"
	}
	path, err := exec.LookPath(tool)
	if err != nil {
		return errors.New("Cần chạy lệnh này bằng root.")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	signal.Ignore(syscall.SIGINT)
	child := exec.Command(path, append([]string{self, "ui"}, withoutDesktop(args)...)...)
	child.Stdin, child.Stderr = os.Stdin, os.Stderr
	output, err := child.StdoutPipe()
	if err != nil {
		return err
	}
	if err := child.Start(); err != nil {
		return err
	}
	lines := bufio.NewScanner(output)
	for lines.Scan() {
		fmt.Println(lines.Text())
		address := openPattern.FindString(lines.Text())
		if address != "" && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "") {
			if err := exec.Command("xdg-open", address).Start(); err != nil {
				fmt.Println("Chưa mở được trình duyệt. Mở đường dẫn trên bằng tay.")
			}
		}
	}
	return child.Wait()
}

func withoutDesktop(args []string) []string {
	var kept []string
	for _, arg := range args {
		if strings.TrimLeft(arg, "-") != "desktop" {
			kept = append(kept, arg)
		}
	}
	return kept
}

// administrators are root and the account that became root to start this program.
func administrators() map[int]bool {
	allowed := map[int]bool{0: true}
	for _, name := range []string{"SUDO_UID", "PKEXEC_UID"} {
		if uid, err := strconv.Atoi(os.Getenv(name)); err == nil {
			allowed[uid] = true
		}
	}
	return allowed
}

// localListener drops the connections of other accounts on this machine before they send anything.
type localListener struct {
	net.Listener
	allowed map[int]bool
}

func (l *localListener) Accept() (net.Conn, error) {
	for {
		connection, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if uid, found := ownerOf(connection); found && l.allowed[uid] {
			return connection, nil
		}
		connection.Close()
	}
}

// ownerOf finds the account behind the other end of a loopback connection in the kernel's table of sockets.
func ownerOf(connection net.Conn) (int, bool) {
	client, server := connection.RemoteAddr().(*net.TCPAddr), connection.LocalAddr().(*net.TCPAddr)
	for file, encode := range map[string]func(*net.TCPAddr) string{"/proc/self/net/tcp": tableAddress, "/proc/self/net/tcp6": mappedAddress} {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 7 && fields[1] == encode(client) && fields[2] == encode(server) {
				uid, err := strconv.Atoi(fields[7])
				return uid, err == nil
			}
		}
	}
	return 0, false
}

// tableAddress writes an address like /proc/net/tcp on the little-endian machines this agent is built for.
func tableAddress(address *net.TCPAddr) string {
	ip := address.IP.To4()
	return fmt.Sprintf("%s:%04X", strings.ToUpper(hex.EncodeToString([]byte{ip[3], ip[2], ip[1], ip[0]})), address.Port)
}

func mappedAddress(address *net.TCPAddr) string {
	return "0000000000000000FFFF0000" + tableAddress(address)
}

// restart puts the updated program in place of this one. The page in the browser stays connected, because the
// listening socket, the key and the session move along.
func restart(listener net.Listener, page *web, args []string) error {
	socket, err := listener.(*net.TCPListener).File()
	if err != nil {
		return err
	}
	if _, err := unix.FcntlInt(socket.Fd(), unix.F_SETFD, 0); err != nil {
		return err
	}
	state := fmt.Sprintf("%s=%d:%s:%s", resumeName, socket.Fd(), page.key, page.session)
	return syscall.Exec(program, append([]string{program, "ui"}, args...), append(os.Environ(), state))
}

func resume(page *web) (net.Listener, error) {
	parts := strings.Split(os.Getenv(resumeName), ":")
	if len(parts) != 3 {
		return nil, nil
	}
	os.Unsetenv(resumeName)
	number, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil, err
	}
	page.key, page.session = parts[1], parts[2]
	socket := os.NewFile(uintptr(number), "listener")
	defer socket.Close()
	return net.FileListener(socket)
}
