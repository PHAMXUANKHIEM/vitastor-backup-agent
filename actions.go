package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	jobRunning = "running"
	jobDone    = "done"
	jobFailed  = "failed"

	serviceRunning = "running"
	serviceStopped = "stopped"
	serviceMissing = "missing"

	maxAsked   = 64 << 10
	maxListed  = 2000
	askTimeout = 20 * time.Second
)

var invitationPattern = regexp.MustCompile(`vitastor-backup://([^/\s]+)/([A-Za-z2-7-]+)\?ca=([0-9a-fA-F]{64})&console=(https?://[^\s&]+)`)

// backend does what the screens ask for. It runs with administrator rights and trusts its caller: who may call
// it is decided by the server in front of it.
type backend struct {
	configDir, stateDir string
	activate            func() error
	nudge               func() error
	serviceState        func() string

	mutex sync.Mutex
	job   *job
	busy  sync.WaitGroup
}

func newBackend(configDir, stateDir string) *backend {
	return &backend{configDir: configDir, stateDir: stateDir, activate: activate, nudge: nudge, serviceState: serviceState}
}

type jobStatus struct {
	Kind       string   `json:"kind"`
	State      string   `json:"state"`
	Step       string   `json:"step,omitempty"`
	Lines      []string `json:"lines,omitempty"`
	Target     string   `json:"target,omitempty"`
	Version    string   `json:"version,omitempty"`
	Files      int64    `json:"files"`
	TotalFiles int64    `json:"total_files"`
	Bytes      int64    `json:"bytes"`
	TotalBytes int64    `json:"total_bytes"`
	Error      string   `json:"error,omitempty"`
}

type job struct {
	mutex  sync.Mutex
	status jobStatus
	cancel context.CancelFunc
}

func (j *job) change(work func(*jobStatus)) {
	j.mutex.Lock()
	defer j.mutex.Unlock()
	work(&j.status)
}

func (j *job) step(text string) {
	j.change(func(s *jobStatus) { s.Step, s.Bytes, s.TotalBytes = text, 0, 0 })
}

func (j *job) snapshot() *jobStatus {
	j.mutex.Lock()
	defer j.mutex.Unlock()
	now := j.status
	now.Lines = append([]string{}, now.Lines...)
	return &now
}

type uiState struct {
	System       string      `json:"system"`
	Version      string      `json:"version"`
	Locked       bool        `json:"locked"`
	Installed    bool        `json:"installed"`
	Service      string      `json:"service"`
	Enrolled     bool        `json:"enrolled"`
	KnowsConsole bool        `json:"knows_console"`
	Machine      string      `json:"machine,omitempty"`
	MachineID    string      `json:"machine_id,omitempty"`
	Server       string      `json:"server,omitempty"`
	Console      string      `json:"console,omitempty"`
	Roots        []string    `json:"roots"`
	Run          *runStatus  `json:"run,omitempty"`
	Link         *linkStatus `json:"link,omitempty"`
	Job          *jobStatus  `json:"job,omitempty"`
}

func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func refuse(w http.ResponseWriter, err error) {
	var reason *statusError
	text := err.Error()
	if errors.As(err, &reason) && reason.message != "" {
		text = reason.message
	}
	reply(w, http.StatusBadRequest, map[string]string{"error": text})
}

func asked[T any](work func(context.Context, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var value T
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAsked)).Decode(&value); err != nil {
			refuse(w, errors.New("Yêu cầu không hợp lệ."))
			return
		}
		found, err := work(r.Context(), value)
		if err != nil {
			refuse(w, err)
			return
		}
		reply(w, http.StatusOK, found)
	}
}

type nothing struct{}

func (b *backend) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) {
		state, err := b.state()
		if err != nil {
			refuse(w, err)
			return
		}
		reply(w, http.StatusOK, state)
	})
	mux.HandleFunc("POST /api/browse", asked(b.browse))
	mux.HandleFunc("POST /api/estimate", asked(b.estimate))
	mux.HandleFunc("POST /api/enroll", asked(b.enroll))
	mux.HandleFunc("POST /api/folders", asked(b.folders))
	mux.HandleFunc("POST /api/backup", asked(b.backUpNow))
	mux.HandleFunc("POST /api/service", asked(func(context.Context, nothing) (any, error) { return nothing{}, b.activate() }))
	mux.HandleFunc("POST /api/restore", asked(b.restore))
	mux.HandleFunc("POST /api/restore/stop", asked(b.stopRestore))
	mux.HandleFunc("POST /api/release", asked(b.release))
	mux.HandleFunc("POST /api/update", asked(b.startUpdate))
	for path, work := range platformActions {
		mux.HandleFunc("POST "+path, asked(func(context.Context, nothing) (any, error) { return nothing{}, work(b) }))
	}
	return mux
}

func (b *backend) read(name string, value any) (bool, error) {
	err := readJSON(filepath.Join(b.stateDir, name), value)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (b *backend) state() (*uiState, error) {
	state := &uiState{System: systemName, Version: version, Service: b.serviceState(), Roots: []string{}}
	state.Installed = state.Service != serviceMissing
	id, run, link, address := &identity{}, &runStatus{}, &linkStatus{}, &consoleAddress{}
	found, err := b.read(stateFile, id)
	if err != nil {
		return nil, err
	}
	state.Enrolled, state.Machine, state.MachineID = found, id.Name, id.Machine
	if found, err = b.read(statusFile, run); err != nil {
		return nil, err
	} else if found {
		state.Run = run
	}
	if found, err = b.read(linkFile, link); err != nil {
		return nil, err
	} else if found {
		state.Link = link
	}
	if err := readJSON(filepath.Join(b.configDir, consoleFile), address); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	state.KnowsConsole, state.Console, state.Server = address.Server != "", address.Page, address.Server
	saved, err := loadConfig(b.configDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if saved != nil {
		state.Server, state.Roots = saved.Server, natives(saved.Roots)
	}
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.job != nil {
		state.Job = b.job.snapshot()
	}
	return state, nil
}

type listing struct {
	Path    string   `json:"path"`
	Parent  string   `json:"parent"`
	Folders []folder `json:"folders"`
	More    bool     `json:"more"`
}

type folder struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (b *backend) browse(_ context.Context, ask struct{ Path string }) (any, error) {
	found := &listing{Path: ask.Path, Folders: []folder{}}
	if ask.Path == "" {
		if tops := topFolders(); tops != nil {
			found.Folders = tops
			return found, nil
		}
		found.Path = "/"
	}
	if err := checkLocal(found.Path); err != nil {
		return nil, err
	}
	found.Path = filepath.Clean(found.Path)
	if parent := filepath.Dir(found.Path); parent != found.Path {
		found.Parent = parent
	}
	entries, err := os.ReadDir(found.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("Không có thư mục %s trên máy này.", found.Path)
	}
	if err != nil {
		return nil, fmt.Errorf("Không mở được %s: %w", found.Path, errors.Unwrap(err))
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if len(found.Folders) == maxListed {
				found.More = true
				break
			}
			found.Folders = append(found.Folders, folder{entry.Name(), filepath.Join(found.Path, entry.Name())})
		}
	}
	sort.SliceStable(found.Folders, func(i, k int) bool {
		return strings.ToLower(found.Folders[i].Name) < strings.ToLower(found.Folders[k].Name)
	})
	return found, nil
}

func (b *backend) estimate(_ context.Context, ask struct{ Roots []string }) (any, error) {
	roots := existing(usualRoots())
	if len(ask.Roots) > 0 {
		var err error
		if roots, err = resolve(ask.Roots); err != nil {
			return nil, err
		}
	}
	size := ""
	if len(roots) > 0 {
		size = estimate(roots)
	}
	return map[string]any{"roots": append([]string{}, natives(roots)...), "size": size}, nil
}

// invitation reads the connection string the console shows for a new machine. A bare code works on a machine
// whose install command already left the address of the console.
func invitation(text string, known consoleAddress) (consoleAddress, string, error) {
	if parts := invitationPattern.FindStringSubmatch(text); parts != nil {
		if code, found := findCode(parts[2]); found {
			return consoleAddress{Server: parts[1], Fingerprint: strings.ToLower(parts[3]), Page: parts[4]}, code, nil
		}
	}
	code, found := findCode(text)
	switch {
	case strings.Contains(text, "vitastor-backup://") || !found && known.Server == "":
		return known, "", errors.New("Chuỗi kết nối chưa đủ. Trên console, bấm Sao chép chuỗi rồi dán lại cả chuỗi.")
	case !found:
		return known, "", errors.New("Mã chưa đúng dạng. Mã có 4 cụm, mỗi cụm 8 chữ hoặc số.")
	case known.Server == "":
		return known, "", errors.New("Máy chưa biết địa chỉ console. Dán chuỗi kết nối thay cho mã ghi danh.")
	}
	return known, code, nil
}

func (b *backend) enroll(ctx context.Context, ask struct{ Text string }) (any, error) {
	known := consoleAddress{}
	if err := readJSON(filepath.Join(b.configDir, consoleFile), &known); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	address, code, err := invitation(ask.Text, known)
	if err != nil {
		return nil, err
	}
	saved, err := loadConfig(b.configDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	id, err := enroll(ctx, b.stateDir, address.Server, address.Fingerprint, code)
	if err != nil {
		var refusal *statusError
		if errors.As(err, &refusal) && refusal.message != "" {
			return nil, err
		}
		return nil, fmt.Errorf("Không kết nối được console %s: %w", address.Server, err)
	}
	if err := writeJSON(filepath.Join(b.configDir, consoleFile), address, 0o640); err != nil {
		return nil, err
	}
	if saved != nil {
		if err := b.apply(config{Server: address.Server, Roots: saved.Roots}); err != nil {
			return nil, err
		}
	}
	return map[string]string{"machine": id.Name}, nil
}

func (b *backend) apply(c config) error {
	return (&setup{configDir: b.configDir, stateDir: b.stateDir, activate: b.activate}).apply(c)
}

func (b *backend) folders(_ context.Context, ask struct{ Roots []string }) (any, error) {
	roots, err := resolve(ask.Roots)
	if err != nil {
		return nil, err
	}
	saved, err := loadConfig(b.configDir)
	if errors.Is(err, fs.ErrNotExist) {
		address := &consoleAddress{}
		if err := readJSON(filepath.Join(b.configDir, consoleFile), address); err != nil {
			return nil, errors.New("Máy chưa kết nối với console.")
		}
		saved = &config{Server: address.Server}
	} else if err != nil {
		return nil, err
	}
	if err := b.apply(config{Server: saved.Server, Roots: roots}); err != nil {
		return nil, err
	}
	return map[string]any{"roots": natives(roots)}, nil
}

func (b *backend) request(ctx context.Context, path string, body, answer any) error {
	connection, err := savedClient(b.configDir, b.stateDir)
	if err != nil {
		return err
	}
	defer connection.http.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	_, err = connection.once(ctx, "POST", path, "", jsonBody(body), answer)
	if refusedWith(err, http.StatusNotFound) {
		return errors.New("Console này chưa hỗ trợ thao tác từ ứng dụng. Nhờ quản trị viên nâng cấp console.")
	}
	return err
}

func (b *backend) backUpNow(ctx context.Context, _ nothing) (any, error) {
	if b.serviceState() != serviceRunning {
		return nil, errors.New("Dịch vụ agent đang dừng. Khởi động lại dịch vụ trước.")
	}
	if err := b.request(ctx, "/backup", nothing{}, &nothing{}); err != nil {
		return nil, err
	}
	return nothing{}, b.nudge()
}

func (b *backend) begin(status jobStatus, work func(context.Context, *job) error) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.job != nil && b.job.snapshot().State == jobRunning {
		return errors.New("Ứng dụng đang làm một việc khác. Chờ việc đó xong.")
	}
	ctx, cancel := context.WithCancel(context.Background())
	status.State = jobRunning
	started := &job{status: status, cancel: cancel}
	b.job = started
	b.busy.Go(func() {
		defer cancel()
		err := work(ctx, started)
		started.change(func(s *jobStatus) {
			if s.State = jobDone; err != nil {
				s.State, s.Error = jobFailed, err.Error()
			}
		})
	})
	return nil
}

func (b *backend) working() bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.job != nil && b.job.snapshot().State == jobRunning
}

func (b *backend) restore(_ context.Context, ask struct{ Code, Target string }) (any, error) {
	if ask.Target == "" {
		return nil, errors.New("Chọn thư mục để ghi dữ liệu khôi phục.")
	}
	if err := checkLocal(ask.Target); err != nil {
		return nil, err
	}
	s := &setup{configDir: b.configDir, stateDir: b.stateDir}
	r, err := s.restorer(ask.Code, ask.Target)
	if err != nil {
		return nil, err
	}
	return nothing{}, b.begin(jobStatus{Kind: "restore", Target: r.target}, func(ctx context.Context, j *job) error {
		r.say = func(format string, values ...any) {
			j.change(func(s *jobStatus) { s.Lines = append(s.Lines, fmt.Sprintf(format, values...)) })
		}
		r.watch = func(files, bytes int64, totals restoreTotals) {
			j.change(func(s *jobStatus) {
				s.Files, s.Bytes, s.TotalFiles, s.TotalBytes = files, bytes, totals.Files, totals.Size
			})
		}
		err := r.run(ctx)
		r.watch(r.files, r.bytes, r.totals)
		return err
	})
}

func (b *backend) stopRestore(context.Context, nothing) (any, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.job != nil && b.job.snapshot().Kind == "restore" {
		b.job.cancel()
	}
	return nothing{}, nil
}
