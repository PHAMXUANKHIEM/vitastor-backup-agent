package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestOtherAccountsOfTheMachineCannotConnect(t *testing.T) {
	for allowed, works := range map[int]bool{os.Getuid(): true, os.Getuid() + 1: false} {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		server.Listener.Close()
		server.Listener = &localListener{Listener: listener, allowed: map[int]bool{allowed: true}}
		server.Start()
		answer, err := http.Get(server.URL)
		if err == nil {
			answer.Body.Close()
		}
		if (err == nil) != works {
			t.Errorf("account %d allowed, connection error %v", allowed, err)
		}
		server.Close()
	}
}
