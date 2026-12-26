package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestTheWindowReachesAdministratorWorkOnlyWhileItIsUnlocked(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}
	f := &front{}
	ask := func(method, path string) (int, string) {
		answer := httptest.NewRecorder()
		f.routes().ServeHTTP(answer, httptest.NewRequest(method, path, strings.NewReader(`{"path":"C:\\"}`)))
		return answer.Code, answer.Body.String()
	}
	if status, body := ask("POST", "/api/browse"); status != http.StatusLocked {
		t.Fatal(status, body)
	}
	if status, body := ask("GET", "/api/state"); status != http.StatusOK || !strings.Contains(body, `"locked":true`) {
		t.Fatal(status, body)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		ended <- serveWindow([]string{"--pipe", "test", "--user", user.User.Sid.String(), "--parent", strconv.Itoa(os.Getpid())})
	}()
	if f.helper, err = connectHelper("test", windows.CurrentProcess()); err != nil {
		t.Fatal(err)
	}
	if status, body := ask("POST", "/api/browse"); status != http.StatusOK || !strings.Contains(body, "Windows") && !strings.Contains(body, "windows") {
		t.Error(status, body)
	}
	if status, body := ask("GET", "/api/state"); status != http.StatusOK || !strings.Contains(body, `"locked":false`) {
		t.Error(status, body)
	}
	f.lock()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the administrator process stays after the window is closed")
	}
}

func TestTheInstalledWindowProgramNeedsNoConsole(t *testing.T) {
	program := make([]byte, 512)
	program[0x3c] = 0x80
	copy(program[0x80:], "PE\x00\x00")
	if err := markSubsystem(program, subsystemWindow); err != nil || program[0x80+24+68] != subsystemWindow {
		t.Error(err, program[0x80+24+68])
	}
	if markSubsystem([]byte("no program"), subsystemWindow) == nil || markSubsystem(make([]byte, 512), subsystemWindow) == nil {
		t.Error("another file is changed")
	}
}

func TestTheTrayTellsWhatNeedsAttention(t *testing.T) {
	now := time.Now()
	for want, state := range map[string]*uiState{
		"dịch vụ đang dừng":           {Service: serviceStopped},
		"chưa thiết lập xong":         {Service: serviceRunning},
		"không kết nối được console":  {Service: serviceRunning, Link: &linkStatus{Error: "x"}},
		"lượt backup gần nhất bị lỗi": {Service: serviceRunning, Link: &linkStatus{Connected: true, State: stateFailed}},
		"console từ chối máy này":     {Service: serviceRunning, Link: &linkStatus{State: stateRefused}},
	} {
		if text, alert := trayText(state); text != want || !alert {
			t.Errorf("%q, alert %v, want %q", text, alert, want)
		}
	}
	if text, alert := trayText(&uiState{Service: serviceRunning, Link: &linkStatus{Connected: true, State: stateComplete, At: now}}); alert || !strings.HasPrefix(text, "backup xong lúc") {
		t.Error(text, alert)
	}
}
