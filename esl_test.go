package main

import (
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

func commandsOf(fs *fakeFreeSWITCH) eslCommands {
	host, port := fs.hostPort()
	return newESLCommands(host, port, "ClueCon-test")
}

func TestESLCommands(t *testing.T) {
	long := `{"rows":"` + strings.Repeat("x", 3*maxESLBody) + `"}`
	client := commandsOf(newFakeFreeSWITCH(t, "ClueCon-test", func(_ int, cmd string, conn net.Conn) bool {
		reply := map[string]string{"uuid_kill gone NORMAL_CLEARING": "-ERR No such channel!\n", "show registrations as json": long}[cmd]
		io.WriteString(conn, apiResponseFrame(reply))
		return false
	}))
	defer client.Close()
	if got, err := client.SendCommand("api uuid_kill gone NORMAL_CLEARING"); err != nil || got != "-ERR No such channel!\n" {
		t.Errorf("a refusal is a reply: %q, %v", got, err)
	}
	if got, err := client.SendCommand("api show registrations as json"); err != nil || got != long {
		t.Errorf("a long list: %d characters, %v", len(got), err)
	}
	if _, err := client.SendCommand("bgapi status"); err == nil {
		t.Error("only api commands are sent")
	}
}

// FreeSWITCH restarted since the last command, without a word: the next one is answered all the same.
func TestESLCommandsAfterARestart(t *testing.T) {
	var restarts atomic.Bool
	fs := newFakeFreeSWITCH(t, "ClueCon-test", func(connNo int, _ string, conn net.Conn) bool {
		io.WriteString(conn, apiResponseFrame("+OK\n"))
		return connNo == 1 && restarts.Load()
	})
	client := commandsOf(fs)
	defer client.Close()
	restarts.Store(true)
	for range 2 {
		if got, err := client.SendCommand("api uuid_transfer x 204"); err != nil || got != "+OK\n" {
			t.Fatalf("%q, %v", got, err)
		}
	}
	if fs.acceptCount() != 2 {
		t.Fatalf("%d connections", fs.acceptCount())
	}
}

func TestESLCommandsWithoutFreeSWITCH(t *testing.T) {
	fs := newFakeFreeSWITCH(t, "ClueCon-test", nil)
	client := commandsOf(fs)
	fs.ln.Close()
	if _, err := client.SendCommand("api status"); err == nil || (&APIHandler{}).getErrorStatusCode(err) != 503 {
		t.Fatalf("%v", err)
	}
}
