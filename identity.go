package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	configFile = "agent.json"
	stateFile  = "identity.json"
	statusFile = "status.json"
	linkFile   = "link.json"
)

// config is what the machine's own administrator controls. The console cannot widen Roots.
type config struct {
	Server string   `json:"server"`
	Roots  []string `json:"roots"`
}

type identity struct {
	Machine     string `json:"machine"`
	Name        string `json:"name"`
	Authority   string `json:"ca"`
	Certificate string `json:"certificate"`
	Key         string `json:"key"`
	PolicyKey   string `json:"policy_key"`
	Revision    int64  `json:"revision"`
}

func readJSON(name string, value any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// writeJSON replaces a file durably.
func writeJSON(name string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	folder := filepath.Dir(name)
	temp, err := os.CreateTemp(folder, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err := errors.Join(protect(temp, folder, mode), writeAll(temp, append(data, '\n')), temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), name); err != nil {
		return err
	}
	return syncDirectory(folder)
}

func writeAll(file *os.File, data []byte) error {
	_, err := file.Write(data)
	return err
}

func loadConfig(folder string) (*config, error) {
	c := &config{}
	if err := readJSON(filepath.Join(folder, configFile), c); err != nil {
		return nil, err
	}
	if err := checkRoots(c.Roots); err != nil {
		return nil, err
	}
	_, _, err := net.SplitHostPort(c.Server)
	return c, err
}

func checkRoots(roots []string) error {
	if len(roots) == 0 || len(roots) > 64 {
		return errors.New("cần từ 1 đến 64 thư mục được phép đọc")
	}
	for _, root := range roots {
		if !path.IsAbs(root) || path.Clean(root) != root {
			return fmt.Errorf("%s phải là đường dẫn tuyệt đối, không có “..” hoặc “/” ở cuối", root)
		}
	}
	return nil
}

func newRequest() (key, request string, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "vitastor-backup-agent"}}, private)
	if err != nil {
		return "", "", err
	}
	raw, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), nil
}

func (id *identity) certificate() (*tls.Certificate, error) {
	certificate, err := tls.X509KeyPair([]byte(id.Certificate), []byte(id.Key))
	if err != nil {
		return nil, err
	}
	certificate.Leaf, err = x509.ParseCertificate(certificate.Certificate[0])
	return &certificate, err
}

func (id *identity) client(server string) (*client, *x509.Certificate, error) {
	certificate, err := id.certificate()
	if err != nil {
		return nil, nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(id.Authority)) {
		return nil, nil, errors.New("CA đã lưu không hợp lệ")
	}
	return newClient(server, &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{*certificate}}),
		certificate.Leaf, nil
}

func enroll(ctx context.Context, stateDir, server, fingerprint, code string) (*identity, error) {
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		return nil, errors.New("--server phải có dạng địa-chỉ:cổng")
	}
	var authority *x509.Certificate
	settings, err := pinnedConfig(host, strings.ToLower(fingerprint), func(found *x509.Certificate) { authority = found })
	if err != nil {
		return nil, err
	}
	key, request, err := newRequest()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id := &identity{}
	if err := newClient(server, settings).call(ctx, "POST", "/enroll", "", 20*time.Second,
		jsonBody(map[string]string{"code": code, "request": request}), id); err != nil {
		return nil, err
	}
	id.Key = key
	id.Authority = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Raw}))
	return id, writeJSON(filepath.Join(stateDir, stateFile), id, 0o600)
}

type policy struct {
	Machine  string   `json:"machine"`
	Policy   string   `json:"policy"`
	Revision int64    `json:"revision"`
	Roots    []string `json:"roots"`
	Excludes []string `json:"excludes"`
	Level    int      `json:"level"`
}

// accept checks a policy against the pinned key, this machine, the last revision and the local limits.
func (id *identity) accept(document, signature string, allowed []string) (*policy, error) {
	public, err := base64.StdEncoding.DecodeString(id.PolicyKey)
	if err != nil || len(public) != ed25519.PublicKeySize {
		return nil, &finalError{"Khoá ký policy đã lưu không hợp lệ. Ghi danh lại máy."}
	}
	sealed, err := base64.StdEncoding.DecodeString(signature)
	if err != nil || !ed25519.Verify(public, []byte(document), sealed) {
		return nil, &finalError{"Agent từ chối policy vì chữ ký không hợp lệ."}
	}
	p := &policy{}
	if err := json.Unmarshal([]byte(document), p); err != nil || p.Machine != id.Machine {
		return nil, &finalError{"Agent từ chối policy vì policy thuộc máy khác."}
	}
	if p.Revision < id.Revision {
		return nil, &finalError{"Agent từ chối policy cũ hơn bản đã nhận."}
	}
	if len(p.Roots) == 0 {
		p.Roots = outermost(allowed)
	}
	if err := checkRoots(p.Roots); err != nil {
		return nil, &finalError{err.Error()}
	}
	for _, root := range p.Roots {
		permitted := false
		for _, limit := range allowed {
			permitted = permitted || inside(root, limit)
		}
		if !permitted {
			return nil, &finalError{fmt.Sprintf("Cấu hình trên máy không cho phép đọc %s.", native(root))}
		}
	}
	if err := checkPatterns(p.Excludes); err != nil {
		return nil, &finalError{err.Error()}
	}
	return p, nil
}
