package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

const (
	sessionCookie = "vita"
	openPath      = "/open"
	contentPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'self'; " +
		"form-action 'none'; base-uri 'none'; frame-ancestors 'none'"
)

//go:embed ui
var screens embed.FS

// web serves the screens on the loopback address. A browser gets in with the key of this process, which only the
// person who started it has seen, and other web pages are refused.
type web struct {
	key, session string
	touched      atomic.Int64
	handler      http.Handler
}

func newWeb(api http.Handler) *web {
	files, err := fs.Sub(screens, "ui")
	if err != nil {
		panic(err)
	}
	// Windows lets other programs change these types in its registry, and a browser refuses a script of another type.
	for extension, kind := range map[string]string{".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml"} {
		if err := mime.AddExtensionType(extension, kind); err != nil {
			panic(err)
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", http.NewCrossOriginProtection().Handler(api))
	mux.Handle("/", http.FileServerFS(files))
	return &web{key: rand.Text(), session: rand.Text(), handler: mux}
}

func (s *web) address(listener net.Listener) string {
	return "http://" + listener.Addr().String() + openPath + "?key=" + s.key
}

func same(given, wanted string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(wanted)) == 1
}

func (s *web) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	head := w.Header()
	head.Set("Content-Security-Policy", contentPolicy)
	head.Set("X-Content-Type-Options", "nosniff")
	head.Set("Referrer-Policy", "no-referrer")
	head.Set("Cache-Control", "no-store")
	// A web page can point its own name at 127.0.0.1, so only the address itself is a valid host.
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil || host != "127.0.0.1" && host != "localhost" {
		http.Error(w, "Địa chỉ không hợp lệ.", http.StatusMisdirectedRequest)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == openPath && same(r.URL.Query().Get("key"), s.key) {
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: s.session, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		s.touched.Store(time.Now().UnixNano())
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || !same(cookie.Value, s.session) {
		http.Error(w, "Phiên đã hết. Mở lại ứng dụng, hoặc dùng đường dẫn mà lệnh vita-agent ui vừa in ra.", http.StatusForbidden)
		return
	}
	s.touched.Store(time.Now().UnixNano())
	s.handler.ServeHTTP(w, r)
}

func (s *web) idle() time.Duration { return time.Since(time.Unix(0, s.touched.Load())) }

func webServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
}
