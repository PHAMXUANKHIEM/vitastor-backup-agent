// Command vitastor-backup-agent backs up folders of a machine to a Vitastor Backup console.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

var version = "dev"

const usage = `Cách dùng:
  vita-agent ui                      mở giao diện
  vita-agent                         ghi danh máy lần đầu, hoặc xem trạng thái
  vita-agent folders [THƯ-MỤC ...]   đổi thư mục được backup
  vita-agent enroll                  ghi danh lại bằng mã mới
  vita-agent restore MÃ THƯ-MỤC-MỚI  ghi dữ liệu đã backup vào một thư mục mới, lệnh lấy trên console
  vita-agent version
` + platformUsage + `
Tuỳ chọn của enroll khi không cài bằng lệnh trên console:
  --server ĐỊA-CHỈ:CỔNG --ca-sha256 MÃ [--console URL] [--code MÃ-GHI-DANH] [--root THƯ-MỤC ...]
`

type list []string

func (l *list) String() string         { return strings.Join(*l, ",") }
func (l *list) Set(value string) error { *l = append(*l, value); return nil }

func main() {
	log.SetFlags(0)
	if err := command(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		holdWindow()
		os.Exit(1)
	}
}

func command(args []string) error {
	name := "setup"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	} else if len(args) == 0 && startedFromDesktop() {
		name = "ui"
	}
	if run, found := appCommands[name]; found {
		return run(args)
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	configDir := flags.String("config-dir", defaultConfigDir, "")
	stateDir := flags.String("state-dir", defaultStateDir, "")
	s := &setup{in: bufio.NewReader(os.Stdin), out: os.Stdout, estimate: estimate, activate: activate}
	var given consoleAddress
	var only bool
	prepare, extra := platformCommands[name]
	if name == "enroll" || name == "install" {
		flags.StringVar(&given.Server, "server", "", "")
		flags.StringVar(&given.Fingerprint, "ca-sha256", "", "")
		flags.StringVar(&given.Page, "console", "", "")
		flags.StringVar(&s.code, "code", "", "")
		flags.Var((*list)(&s.roots), "root", "")
		flags.BoolVar(&only, "only", false, "")
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errors.New("tham số không hợp lệ")
	}
	if name == "restore" && flags.NArg() != 2 || name != "restore" && name != "folders" && flags.NArg() > 0 {
		return errors.New(usage)
	}
	switch name {
	case "run":
		return serve(newService(*configDir, *stateDir))
	case "version":
		fmt.Println(version)
		return nil
	case "setup", "status", "enroll", "folders", "restore":
	default:
		if !extra {
			return errors.New(usage)
		}
	}
	if err := asRoot(); err != nil {
		return err
	}
	s.configDir, s.stateDir = *configDir, *stateDir
	if extra {
		if err := prepare(s); err != nil || name != "install" || only {
			return err
		}
	}
	if err := readJSON(filepath.Join(s.configDir, consoleFile), &s.console); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if given != (consoleAddress{}) {
		s.console = given
		if err := writeJSON(filepath.Join(s.configDir, consoleFile), given, 0o640); err != nil {
			return err
		}
	}
	if name == "restore" {
		return s.restore(flags.Arg(0), flags.Arg(1))
	}
	if name == "folders" {
		s.roots = flags.Args()
		return s.folders()
	}
	return s.run(context.Background(), name == "enroll")
}
