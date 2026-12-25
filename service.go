package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	enrollPoll  = 10 * time.Second
	revokedPoll = time.Minute
	clockLayout = "15:04 02/01/2006"

	stateIdle     = "idle"
	stateRunning  = "running"
	stateComplete = "complete"
	stateFailed   = "failed"
	stateRefused  = "refused"
)

// runStatus tells vita-agent what the service did last.
type runStatus struct {
	State string    `json:"state"`
	At    time.Time `json:"at"`
	Files int64     `json:"files,omitempty"`
	Size  int64     `json:"size,omitempty"`
	Error string    `json:"error,omitempty"`
}

var errStopped = errors.New("console đã dừng lượt chạy hoặc giao lượt cho phiên khác")

type service struct {
	configDir, stateDir string
	config              *config
	identity            *identity
	client              *client
	renewAt             time.Time

	mutex  sync.Mutex
	run    string
	commit bool
	cancel context.CancelCauseFunc
	wake   chan struct{}
	active sync.WaitGroup
}

func (s *service) report(now runStatus) {
	now.At = time.Now()
	if err := writeJSON(filepath.Join(s.stateDir, statusFile), now, 0o600); err != nil {
		log.Printf("Không ghi được trạng thái: %v", err)
	}
}

type heartbeatReply struct {
	Active bool    `json:"active"`
	Offer  *string `json:"offer"`
	Poll   int     `json:"poll_seconds"`
}

func (s *service) load() error {
	c, err := loadConfig(s.configDir)
	if err != nil {
		return err
	}
	id := &identity{}
	if err := readJSON(filepath.Join(s.stateDir, stateFile), id); err != nil {
		return err
	}
	connection, leaf, err := id.client(c.Server)
	if err != nil {
		return err
	}
	s.config, s.identity, s.client = c, id, connection
	s.renewAt = leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) / 2)
	return nil
}

func (s *service) current() string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.run
}

func sleep(ctx context.Context, wait time.Duration, wake <-chan struct{}) {
	select {
	case <-ctx.Done():
	case <-wake:
	case <-time.After(wait):
	}
}

func (s *service) serve(ctx context.Context) error {
	s.wake = make(chan struct{}, 1)
	defer s.active.Wait()
	waiting, connected := false, false
	for ctx.Err() == nil {
		if s.client == nil {
			err := s.load()
			if errors.Is(err, fs.ErrNotExist) {
				if !waiting {
					log.Print("Máy chưa ghi danh. Chạy: " + agentCommand)
				}
				waiting = true
				sleep(ctx, enrollPoll, nil)
				continue
			}
			if err != nil {
				return err
			}
			log.Printf("Kết nối tới %s với tên %s (%s)", s.config.Server, s.identity.Name, s.identity.Machine)
		}
		wait, err := s.beat(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("Heartbeat lỗi: %v", err)
		}
		if err == nil && !connected {
			connected = true
			if _, err := os.Stat(filepath.Join(s.stateDir, statusFile)); errors.Is(err, fs.ErrNotExist) && s.current() == "" {
				s.report(runStatus{State: stateIdle})
			}
		}
		if refusedWith(err, http.StatusForbidden) {
			s.stop(errStopped)
			s.active.Wait()
			s.report(runStatus{State: stateRefused, Error: refusal(err)})
			// A new enrollment replaces the identity file, so read it again before the next try.
			s.client, wait = nil, revokedPoll
		}
		sleep(ctx, wait, s.wake)
	}
	return nil
}

// stop cancels the running backup, unless the console already has its commit and will finish it alone.
func (s *service) stop(cause error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.cancel != nil && !s.commit {
		s.cancel(cause)
	}
}

func shorten(text string) string {
	const limit = 3000
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "..."
}

func (s *service) beat(ctx context.Context) (time.Duration, error) {
	wait := 30 * time.Second
	host, _ := os.Hostname()
	run := s.current()
	reply := &heartbeatReply{}
	attempt, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := s.client.once(attempt, "POST", "/heartbeat", "", jsonBody(map[string]any{
		"hostname": host, "os": osName(), "version": version, "roots": s.config.Roots, "run": run}), reply)
	if err != nil {
		return wait, err
	}
	if reply.Poll > 0 {
		wait = time.Duration(reply.Poll) * time.Second
	}
	if run != "" {
		if !reply.Active {
			s.stop(errStopped)
		}
		return wait, nil
	}
	if time.Now().After(s.renewAt) {
		if err := s.renew(ctx); err != nil {
			return wait, fmt.Errorf("gia hạn chứng chỉ: %w", err)
		}
	}
	if reply.Offer != nil {
		s.start(ctx, *reply.Offer)
	}
	return wait, nil
}

// renew runs only between backups, so no request is in flight on the old certificate.
func (s *service) renew(ctx context.Context) error {
	key, request, err := newRequest()
	if err != nil {
		return err
	}
	var reply struct {
		Certificate string `json:"certificate"`
	}
	if err := s.client.call(ctx, "POST", "/renew", "", requestTimeout,
		jsonBody(map[string]string{"request": request}), &reply); err != nil {
		return err
	}
	next := *s.identity
	next.Certificate, next.Key = reply.Certificate, key
	if err := writeJSON(filepath.Join(s.stateDir, stateFile), &next, 0o600); err != nil {
		return err
	}
	log.Print("Đã gia hạn chứng chỉ")
	return s.load()
}

func (s *service) start(ctx context.Context, run string) {
	inner, cancel := context.WithCancelCause(ctx)
	s.mutex.Lock()
	s.run, s.cancel = run, cancel
	s.mutex.Unlock()
	s.active.Go(func() {
		defer cancel(nil)
		s.backUp(inner, run)
		s.mutex.Lock()
		s.run, s.cancel, s.commit = "", nil, false
		s.mutex.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	})
}

func (s *service) backUp(ctx context.Context, run string) {
	started := time.Now()
	claimed := &claim{}
	var lease [16]byte
	rand.Read(lease[:])
	request := jsonBody(map[string]string{"lease": hex.EncodeToString(lease[:])})
	if err := s.client.call(ctx, "POST", "/runs/"+run+"/claim", "", requestTimeout, request, claimed); err != nil {
		log.Printf("Không nhận được lượt %s: %v", run[:8], err)
		return
	}
	log.Printf("Bắt đầu lượt %s", run[:8])
	s.report(runStatus{State: stateRunning})
	done, u, err := s.attempt(ctx, run, claimed)
	read, sent := int64(0), int64(0)
	if u != nil {
		read, sent = u.read, u.sent.Load()
	}
	seconds := time.Since(started).Seconds()
	if err == nil {
		log.Printf("Xong lượt %s: %d file, đọc %d byte, gửi %d byte trong %.1f giây", run[:8], done.Files, read, sent, seconds)
		s.report(runStatus{State: stateComplete, Files: done.Files, Size: done.Size})
		return
	}
	log.Printf("Lượt %s dừng sau %.1f giây, đã đọc %d byte, gửi %d byte: %v", run[:8], seconds, read, sent, err)
	s.report(runStatus{State: stateFailed, Error: shorten(err.Error())})
	if errors.Is(err, errStopped) || refusedWith(err, http.StatusForbidden) || ctx.Err() != nil {
		return
	}
	var final *finalError
	report, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.client.call(report, "POST", "/runs/"+run+"/fail", claimed.Lease, 20*time.Second, jsonBody(map[string]any{
		"error": shorten(err.Error()), "final": errors.As(err, &final)}), &struct{}{}); err != nil {
		log.Printf("Không báo được lỗi của lượt %s: %v", run[:8], err)
	}
}

func (s *service) attempt(ctx context.Context, run string, claimed *claim) (*result, *upload, error) {
	p, err := s.identity.accept(claimed.Document, claimed.Signature, s.config.Roots)
	if err != nil {
		return nil, nil, err
	}
	if p.Revision > s.identity.Revision {
		s.identity.Revision = p.Revision
		if err := writeJSON(filepath.Join(s.stateDir, stateFile), s.identity, 0o600); err != nil {
			return nil, nil, err
		}
	}
	return backUp(ctx, s.client, s.identity, run, claimed, p, s.stateDir, func() {
		s.mutex.Lock()
		s.commit = true
		s.mutex.Unlock()
	})
}
