package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	maxPackage    = 256 << 20
	healthyWithin = 90 * time.Second
	healthyPoll   = 500 * time.Millisecond
)

var (
	packagePattern = regexp.MustCompile(`^vitastor-backup-agent_([0-9]+(?:\.[0-9]+)*)_[a-z0-9_]+\.(?:deb|exe)$`)
	digestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// release is the newest agent package the console has for this system. It arrives over the connection that is
// pinned to the console's own CA, as does the package itself.
type release struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

func platform() map[string]string {
	return map[string]string{"system": systemName, "arch": runtime.GOARCH}
}

func numbers(version string) ([]int, bool) {
	var found []int
	for _, part := range strings.Split(version, ".") {
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		found = append(found, number)
	}
	return found, true
}

func newer(offered, current string) bool {
	next, valid := numbers(offered)
	now, known := numbers(current)
	if !valid || !known {
		return false
	}
	for i := range max(len(next), len(now)) {
		a, b := 0, 0
		if i < len(next) {
			a = next[i]
		}
		if i < len(now) {
			b = now[i]
		}
		if a != b {
			return a > b
		}
	}
	return false
}

func (b *backend) offered(ctx context.Context) (*release, error) {
	found := &release{}
	if err := b.request(ctx, "/release", platform(), found); err != nil {
		return nil, err
	}
	if found.Name == "" {
		return found, nil
	}
	parts := packagePattern.FindStringSubmatch(found.Name)
	if parts == nil || parts[1] != found.Version || !digestPattern.MatchString(found.SHA256) || found.Size <= 0 || found.Size > maxPackage {
		return nil, errors.New("Console trả về thông tin bản cập nhật không hợp lệ.")
	}
	return found, nil
}

func (b *backend) release(ctx context.Context, _ nothing) (any, error) {
	found, err := b.offered(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"release": found, "newer": newer(found.Version, version)}, nil
}

// startUpdate replaces the agent with the version the person at the machine saw and confirmed.
func (b *backend) startUpdate(ctx context.Context, ask struct{ Version string }) (any, error) {
	if b.serviceState() != serviceRunning {
		return nil, errors.New("Dịch vụ agent đang dừng. Khởi động lại dịch vụ trước khi cập nhật.")
	}
	run := &runStatus{}
	if _, err := b.read(statusFile, run); err != nil {
		return nil, err
	}
	if run.State == stateRunning {
		return nil, errors.New("Máy đang backup. Chờ lượt này xong rồi cập nhật.")
	}
	if err := packageReady(); err != nil {
		return nil, err
	}
	found, err := b.offered(ctx)
	if err != nil {
		return nil, err
	}
	if found.Version != ask.Version || !newer(found.Version, version) {
		return nil, errors.New("Console vừa đổi bản cập nhật. Kiểm tra lại rồi cập nhật.")
	}
	return nothing{}, b.begin(jobStatus{Kind: "update", Version: found.Version}, func(ctx context.Context, j *job) error {
		return b.update(ctx, j, found)
	})
}

func (b *backend) update(ctx context.Context, j *job, next *release) error {
	folder, err := updateFolder()
	if err != nil {
		return err
	}
	j.step("Đang tải bản " + next.Version)
	file := filepath.Join(folder, next.Name)
	defer os.Remove(file)
	if err := b.download(ctx, j, next, file); err != nil {
		return err
	}
	j.step("Đang kiểm tra file")
	if err := checkPackage(file, next); err != nil {
		return err
	}
	previous, err := keepCurrent(folder)
	if err != nil {
		return fmt.Errorf("Chưa cập nhật vì không giữ lại được bản %s: %w", version, err)
	}
	return b.replace(j, file, previous, next.Version)
}

// replace installs a package and goes back to the previous one unless the new agent reaches the console.
func (b *backend) replace(j *job, file, previous, wanted string) error {
	j.step("Đang cài bản " + wanted)
	err := b.put(j, file, wanted)
	if err == nil {
		return nil
	}
	j.step("Bản mới không chạy được, đang quay về bản " + version)
	if undo := b.put(j, previous, version); undo != nil {
		return fmt.Errorf("Bản %s không chạy được: %w\nChưa quay về được bản %s: %v\nCài lại agent bằng file trên console.",
			wanted, err, version, undo)
	}
	return fmt.Errorf("Bản %s không chạy được: %w\nMáy đã quay về bản %s và vẫn backup bình thường.", wanted, err, version)
}

func (b *backend) put(j *job, file, wanted string) error {
	started := time.Now()
	if err := installPackage(file); err != nil {
		return err
	}
	j.step("Đang chờ bản " + wanted + " kết nối với console")
	link := &linkStatus{}
	for time.Since(started) < healthyWithin {
		if _, err := b.read(linkFile, link); err != nil {
			return err
		}
		if link.Version == wanted && link.Connected && link.Since.After(started) {
			return nil
		}
		time.Sleep(healthyPoll)
	}
	if link.Version == wanted && link.Error != "" {
		return errors.New(link.Error)
	}
	return fmt.Errorf("dịch vụ không kết nối được console sau %.0f giây", healthyWithin.Seconds())
}

func (b *backend) download(ctx context.Context, j *job, next *release, name string) error {
	connection, err := savedClient(b.configDir, b.stateDir)
	if err != nil {
		return err
	}
	defer connection.http.CloseIdleConnections()
	ask := platform()
	ask["name"] = next.Name
	body, err := connection.open(ctx, "/release/file", ask)
	if err != nil {
		return fmt.Errorf("Không tải được bản cập nhật: %w", err)
	}
	defer body.Close()
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	digest := sha256.New()
	in := io.TeeReader(io.LimitReader(body, next.Size+1), digest)
	size, block := int64(0), make([]byte, 256<<10)
	for {
		count, err := in.Read(block)
		if _, err := file.Write(block[:count]); err != nil {
			return err
		}
		size += int64(count)
		j.change(func(s *jobStatus) { s.Bytes, s.TotalBytes = size, next.Size })
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("Không tải được bản cập nhật: %w", err)
		}
	}
	if size != next.Size || hex.EncodeToString(digest.Sum(nil)) != next.SHA256 {
		return errors.New("File tải về không đúng SHA-256. Agent chưa bị thay đổi.")
	}
	return errors.Join(file.Sync(), file.Close())
}
