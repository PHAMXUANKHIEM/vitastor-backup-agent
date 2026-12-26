package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const (
	apiBase        = "/agent/v1"
	requestTimeout = 2 * time.Minute
	commitTimeout  = 30 * time.Minute
	retryWindow    = 10 * time.Minute
	maxBackoff     = 15 * time.Second
	maxReply       = 4 << 20
)

type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("console trả lời %d: %s", e.status, e.message)
}

func refusedWith(err error, status int) bool {
	var refusal *statusError
	return errors.As(err, &refusal) && refusal.status == status
}

type client struct {
	server string
	http   *http.Client
}

func newClient(server string, config *tls.Config) *client {
	config.MinVersion = tls.VersionTLS13
	return &client{server: server, http: &http.Client{Transport: &http.Transport{
		TLSClientConfig:       config,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		MaxConnsPerHost:       uploaders + 2,
		MaxIdleConnsPerHost:   uploaders + 2,
		IdleConnTimeout:       60 * time.Second,
		WriteBufferSize:       256 << 10,
		DisableCompression:    true,
		ExpectContinueTimeout: time.Second,
	}}}
}

// pinnedConfig trusts only a server whose chain contains the CA with the given SHA-256, and hands that
// CA to keep.
func pinnedConfig(host, fingerprint string, keep func(*x509.Certificate)) (*tls.Config, error) {
	want, err := hex.DecodeString(fingerprint)
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("--ca-sha256 phải là 64 ký tự hex lấy từ trang Máy")
	}
	return &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(state tls.ConnectionState) error {
		for _, authority := range state.PeerCertificates {
			if sum := sha256.Sum256(authority.Raw); !bytes.Equal(sum[:], want) {
				continue
			}
			pool := x509.NewCertPool()
			pool.AddCert(authority)
			if _, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, DNSName: host}); err != nil {
				return err
			}
			keep(authority)
			return nil
		}
		return errors.New("máy chủ không dùng CA có mã SHA-256 đã nhập")
	}}, nil
}

func (c *client) once(ctx context.Context, method, path, lease string, body func() (io.ReadCloser, int64, error),
	reply any) (time.Duration, error) {
	reader, size, err := body()
	if err != nil {
		return 0, &finalError{err.Error()}
	}
	request, err := http.NewRequestWithContext(ctx, method, "https://"+c.server+apiBase+path, reader)
	if err != nil {
		reader.Close()
		return 0, err
	}
	request.ContentLength = size
	if size == 0 {
		request.Body = http.NoBody
	}
	if lease != "" {
		request.Header.Set("X-Lease", lease)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxReply))
	if err != nil {
		return 0, err
	}
	if response.StatusCode == http.StatusOK {
		return 0, json.Unmarshal(data, reply)
	}
	seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
	return time.Duration(seconds) * time.Second, refused(response.StatusCode, data)
}

func refused(status int, data []byte) error {
	var refusal struct {
		Error string `json:"error"`
	}
	json.Unmarshal(data, &refusal)
	return &statusError{status, refusal.Error}
}

// open sends a request whose answer is a stream. The caller reads it to its end and closes it.
func (c *client) open(ctx context.Context, path string, value any) (io.ReadCloser, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", "https://"+c.server+apiBase+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusOK {
		return response.Body, nil
	}
	defer response.Body.Close()
	if data, err = io.ReadAll(io.LimitReader(response.Body, maxReply)); err != nil {
		return nil, err
	}
	return nil, refused(response.StatusCode, data)
}

// call repeats a request through network failures and busy replies. Every request of the protocol is
// safe to repeat.
func (c *client) call(ctx context.Context, method, path, lease string, timeout time.Duration,
	body func() (io.ReadCloser, int64, error), reply any) error {
	started, backoff := time.Now(), time.Second
	for {
		attempt, cancel := context.WithTimeout(ctx, timeout)
		wait, err := c.once(attempt, method, path, lease, body, reply)
		cancel()
		if err == nil {
			return nil
		}
		var refusal *statusError
		var final *finalError
		var verification *tls.CertificateVerificationError
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if errors.As(err, &final) || errors.As(err, &verification) || errors.As(err, &refusal) &&
			refusal.status != http.StatusTooManyRequests && refusal.status != http.StatusServiceUnavailable {
			return err
		}
		if time.Since(started) > max(retryWindow, timeout) {
			return err
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(max(wait, backoff)):
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

func bytesBody(data []byte) func() (io.ReadCloser, int64, error) {
	return func() (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
	}
}

func jsonBody(value any) func() (io.ReadCloser, int64, error) {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return bytesBody(data)
}
