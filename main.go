// Command vitastor-backup-agent backs up folders of a Linux machine to a Vitastor Backup console.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

const usage = `Cách dùng:
  vitastor-backup-agent enroll --server ĐỊA-CHỈ:CỔNG --ca-sha256 MÃ --root THƯ-MỤC [--root ...] [--code MÃ-GHI-DANH]
  vitastor-backup-agent run
  vitastor-backup-agent status
  vitastor-backup-agent version

enroll đọc mã ghi danh từ bàn phím khi không có --code.
`

type list []string

func (l *list) String() string         { return strings.Join(*l, ",") }
func (l *list) Set(value string) error { *l = append(*l, value); return nil }

func main() {
	log.SetFlags(0)
	if err := command(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func command(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	configDir := flags.String("config-dir", "/etc/vitastor-backup-agent", "")
	stateDir := flags.String("state-dir", "/var/lib/vitastor-backup-agent", "")
	var roots list
	var server, fingerprint, code string
	if args[0] == "enroll" {
		flags.StringVar(&server, "server", "", "")
		flags.StringVar(&fingerprint, "ca-sha256", "", "")
		flags.StringVar(&code, "code", "", "")
		flags.Var(&roots, "root", "")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return errors.New("tham số không hợp lệ")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "enroll":
		if code == "" {
			fmt.Fprint(os.Stderr, "Mã ghi danh: ")
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil && line == "" {
				return errors.New("chưa nhập mã ghi danh")
			}
			code = strings.TrimSpace(line)
		}
		id, err := enroll(ctx, *configDir, *stateDir, config{Server: server, Roots: roots}, fingerprint, code)
		if err != nil {
			return fmt.Errorf("ghi danh không thành công: %w", err)
		}
		fmt.Printf("Đã ghi danh máy %s (%s).\n", id.Name, id.Machine)
		return nil
	case "run":
		return (&service{configDir: *configDir, stateDir: *stateDir}).serve(ctx)
	case "status":
		return status(*configDir, *stateDir)
	case "version":
		fmt.Println(version)
		return nil
	}
	return errors.New(usage)
}

func status(configDir, stateDir string) error {
	c, err := loadConfig(configDir)
	if err != nil {
		return err
	}
	id := &identity{}
	if err := readJSON(filepath.Join(stateDir, stateFile), id); err != nil {
		return err
	}
	certificate, err := id.certificate()
	if err != nil {
		return err
	}
	fmt.Printf("Máy: %s (%s)\nConsole: %s\nThư mục được phép: %s\nChứng chỉ hết hạn: %s\n", id.Name, id.Machine,
		c.Server, strings.Join(c.Roots, ", "), certificate.Leaf.NotAfter.Local().Format(time.DateTime))
	return nil
}
