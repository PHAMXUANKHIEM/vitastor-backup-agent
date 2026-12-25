package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	consoleFile   = "console.json"
	estimateLimit = 3 * time.Second
	firstRunWait  = time.Minute
)

var codePattern = regexp.MustCompile(`[A-Z2-7]{8}(?:[ -]?[A-Z2-7]{8}){3}`)

// consoleAddress is what the install command of the Máy page leaves on the machine.
type consoleAddress struct {
	Server      string `json:"server"`
	Fingerprint string `json:"ca_sha256"`
	Page        string `json:"console"`
}

type setup struct {
	configDir, stateDir string
	console             consoleAddress
	code                string
	roots               []string
	in                  *bufio.Reader
	out                 io.Writer
	estimate            func([]string) string
	activate            func() error
}

func (s *setup) say(format string, values ...any) { fmt.Fprintf(s.out, format+"\n", values...) }

func (s *setup) ask(question string) (string, error) {
	fmt.Fprint(s.out, question)
	line, err := s.in.ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(s.out)
		return "", errors.New("chưa nhập xong. Để tiếp tục, chạy lại: " + agentCommand)
	}
	return strings.TrimSpace(line), nil
}

// findCode takes the enrollment code out of whatever the terminal delivered: extra text, a code pasted
// twice, or the marks a terminal puts around pasted text.
func findCode(text string) (string, bool) {
	found := ""
	for _, match := range codePattern.FindAllString(strings.ToUpper(text), -1) {
		match = strings.NewReplacer("-", "", " ", "").Replace(match)
		if found != "" && found != match {
			return "", false
		}
		found = match
	}
	return found, found != ""
}

// run enrolls the machine when it has no identity, asks for folders when it has none, and starts the
// service. A setup that was interrupted continues where it stopped.
func (s *setup) run(ctx context.Context, again bool) error {
	id := &identity{}
	err := readJSON(filepath.Join(s.stateDir, stateFile), id)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	saved, configErr := loadConfig(s.configDir)
	if configErr != nil && !errors.Is(configErr, fs.ErrNotExist) {
		return configErr
	}
	if err != nil || again {
		if id, err = s.enroll(ctx); err != nil {
			return err
		}
		s.say("Đã ghi danh máy %s.\n", id.Name)
	} else if saved != nil {
		return s.overview(id, saved)
	}
	if len(s.roots) == 0 {
		proposed := existing(usualRoots())
		if saved != nil {
			proposed = saved.Roots
		}
		if s.roots, err = s.askRoots(proposed); err != nil {
			return err
		}
	} else if s.roots, err = resolve(s.roots); err != nil {
		return err
	}
	server := s.console.Server
	if server == "" && saved != nil {
		server = saved.Server
	}
	if err := s.apply(config{Server: server, Roots: s.roots}); err != nil {
		return err
	}
	return s.follow(id)
}

func (s *setup) enroll(ctx context.Context) (*identity, error) {
	if s.console.Server == "" || s.console.Fingerprint == "" {
		return nil, errors.New("máy chưa biết địa chỉ console. Mở trang Máy trên console, chọn Thêm máy rồi chạy lệnh cài đặt ở đó")
	}
	given := s.code != ""
	for {
		if !given {
			line, err := s.ask("Mã ghi danh: ")
			if err != nil {
				return nil, err
			}
			s.code = line
		}
		code, found := findCode(s.code)
		err := errors.New("Mã chưa đúng dạng. Mã có 4 cụm, mỗi cụm 8 chữ hoặc số. Sao chép lại cả mã từ trang Máy.")
		if found {
			var id *identity
			if id, err = enroll(ctx, s.stateDir, s.console.Server, s.console.Fingerprint, code); err == nil {
				return id, nil
			}
			var refusal *statusError
			if !errors.As(err, &refusal) {
				return nil, fmt.Errorf("không ghi danh được với console %s: %w", s.console.Server, err)
			}
			err = errors.New(refusal.message)
		}
		if given {
			return nil, err
		}
		s.say("%v", err)
	}
}

func (s *setup) askRoots(roots []string) ([]string, error) {
	for {
		question := "Nhập các thư mục cần backup, cách nhau bằng " + separatorName + ": "
		if len(roots) > 0 {
			s.say("Thư mục sẽ backup (%s):\n  %s", s.estimate(roots), strings.Join(natives(roots), "\n  "))
			s.say("Agent chỉ được đọc, không sửa được file trên máy này.")
			question = "Enter để đồng ý, hoặc nhập danh sách khác, cách nhau bằng " + separatorName + ": "
		}
		line, err := s.ask(question)
		if err != nil {
			return nil, err
		}
		if line == "" && len(roots) > 0 {
			return roots, nil
		}
		chosen, err := resolve(splitNames(line))
		if err != nil {
			s.say("%v\n", err)
			continue
		}
		roots = chosen
	}
}

func (s *setup) apply(c config) error {
	if err := writeJSON(filepath.Join(s.configDir, configFile), c, 0o640); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.stateDir, statusFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.activate()
}

// follow waits for the first backup. Leaving early is safe: the service does the work.
func (s *setup) follow(id *identity) error {
	s.say("\nĐang backup lần đầu. Có thể nhấn Ctrl+C để thoát, backup vẫn chạy.")
	started, connected := time.Now(), false
	for {
		now := &runStatus{}
		err := readJSON(filepath.Join(s.stateDir, statusFile), now)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		switch now.State {
		case stateComplete:
			s.say("Xong: %d file, %s.", now.Files, sizeText(now.Size))
			s.link(id)
			return nil
		case stateFailed:
			s.link(id)
			return fmt.Errorf("Backup lỗi: %s", now.Error)
		case stateRefused:
			return errors.New(now.Error)
		case stateIdle:
			connected = true
		}
		if now.State != stateRunning && time.Since(started) > firstRunWait {
			if !connected {
				return errors.New("chưa kết nối được console. Agent vẫn tự thử lại. Xem lỗi: " + logCommand)
			}
			s.say("Máy đã kết nối nhưng console chưa giao lượt backup. Chọn Backup ngay ở trang của máy này.")
			s.link(id)
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (s *setup) link(id *identity) {
	if s.console.Page != "" {
		s.say("Xem file đã backup: %s/machine-history?machine=%s", s.console.Page, id.Machine)
	}
}

func (s *setup) overview(id *identity, c *config) error {
	last := &runStatus{}
	if err := readJSON(filepath.Join(s.stateDir, statusFile), last); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if last.State == stateRefused {
		s.say("%s", last.Error)
		return s.run(context.Background(), true)
	}
	s.say("Máy %s đã ghi danh với %s.", id.Name, c.Server)
	s.say("Thư mục được backup: %s", strings.Join(natives(c.Roots), ", "))
	switch last.State {
	case stateRunning:
		s.say("Đang backup, bắt đầu lúc %s.", last.At.Local().Format(clockLayout))
	case stateComplete:
		s.say("Backup gần nhất: %s, %d file, %s.", last.At.Local().Format(clockLayout), last.Files, sizeText(last.Size))
	case stateFailed:
		s.say("Backup lúc %s bị lỗi: %s", last.At.Local().Format(clockLayout), last.Error)
	}
	s.link(id)
	s.say("Đổi thư mục: %s folders", agentCommand)
	return nil
}

func (s *setup) folders() error {
	c, err := loadConfig(s.configDir)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("máy chưa ghi danh. Chạy trước: " + agentCommand)
	}
	if err != nil {
		return err
	}
	if len(s.roots) == 0 {
		s.roots, err = s.askRoots(c.Roots)
	} else {
		s.roots, err = resolve(s.roots)
	}
	if err != nil {
		return err
	}
	if err := s.apply(config{Server: c.Server, Roots: s.roots}); err != nil {
		return err
	}
	s.say("Đã lưu: %s", strings.Join(natives(s.roots), ", "))
	s.say("Lượt backup sau dùng danh sách này. Nếu console đang ghi thư mục riêng cho máy, sửa thêm ở trang của máy.")
	return nil
}

// resolve turns what the administrator typed into folders the walker accepts: real paths, none inside
// another.
func resolve(names []string) ([]string, error) {
	var roots []string
	for _, name := range names {
		if err := checkLocal(name); err != nil {
			return nil, err
		}
		real, err := filepath.EvalSymlinks(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("Không có thư mục %s trên máy này.", name)
		}
		if err != nil {
			return nil, err
		}
		roots = append(roots, wire(real))
	}
	roots = outermost(roots)
	return roots, checkRoots(roots)
}

func natives(names []string) []string {
	shown := make([]string, len(names))
	for i, name := range names {
		shown[i] = native(name)
	}
	return shown
}

func outermost(names []string) []string {
	sorted := append([]string{}, names...)
	sort.Strings(sorted)
	var roots []string
	for _, name := range sorted {
		covered := false
		for _, root := range roots {
			covered = covered || inside(name, root)
		}
		if !covered {
			roots = append(roots, name)
		}
	}
	return roots
}

func existing(names []string) []string {
	var found []string
	for _, name := range names {
		info, err := os.Lstat(name)
		if err != nil || !info.IsDir() {
			continue
		}
		if entries, err := os.ReadDir(name); err == nil && len(entries) > 0 {
			found = append(found, wire(name))
		}
	}
	return found
}

// estimate adds up file sizes for a few seconds, so nobody starts copying a full disk by accident.
func estimate(roots []string) string {
	total, deadline, late := int64(0), time.Now().Add(estimateLimit), false
	for _, root := range roots {
		filepath.WalkDir(native(root), func(_ string, item fs.DirEntry, err error) error {
			if late = late || time.Now().After(deadline); late {
				return fs.SkipAll
			}
			if err == nil && item.Type().IsRegular() {
				if info, err := item.Info(); err == nil {
					total += info.Size()
				}
			}
			return nil
		})
	}
	if late {
		return "hơn " + sizeText(total)
	}
	return "khoảng " + sizeText(total)
}

func sizeText(bytes int64) string {
	value, units := float64(bytes), []string{"B", "KiB", "MiB", "GiB", "TiB"}
	index := 0
	for value >= 1024 && index < len(units)-1 {
		value, index = value/1024, index+1
	}
	if index == 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	return strings.Replace(fmt.Sprintf("%.1f %s", value, units[index]), ".", ",", 1)
}

func refusal(err error) string {
	var reply *statusError
	if errors.As(err, &reply) && reply.status == http.StatusForbidden && reply.message != "" {
		return reply.message
	}
	return "Console từ chối máy này."
}
