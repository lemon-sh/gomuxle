package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

type closeCountWriter struct {
	bytes.Buffer
	closes int
}

func (c *closeCountWriter) Close() error {
	c.closes++
	return nil
}

func TestStdioRWC(t *testing.T) {
	in := bytes.NewBufferString("hello")
	out := &closeCountWriter{}
	rwc := newStdioRWC(in, out)

	buf := make([]byte, 5)
	n, err := rwc.Read(buf)
	if err != nil || n != 5 || string(buf) != "hello" {
		t.Fatalf("Read got (%q, %d, %v), want (\"hello\", 5, nil)", string(buf[:n]), n, err)
	}

	if _, err := rwc.Write([]byte("world")); err != nil {
		t.Fatalf("Write error: %v", err)
	}
	if out.String() != "world" {
		t.Fatalf("Write buffer got %q, want %q", out.String(), "world")
	}

	if err := rwc.Close(); err != nil {
		t.Fatalf("first Close error: %v", err)
	}
	if err := rwc.Close(); err != nil {
		t.Fatalf("second Close error: %v", err)
	}
	if out.closes != 1 {
		t.Fatalf("expected underlying WriteCloser closed once, got %d", out.closes)
	}
}

func TestBuildSSHArgs(t *testing.T) {
	got := buildSSHArgs([]string{"user@host", "./muxsocks", "server"})
	want := []string{"-T", "-e", "none", "-o", "ClearAllForwardings=yes", "user@host", "./muxsocks", "server"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildSSHArgs got %v, want %v", got, want)
	}
}

// socks5HandshakeDomain performs a SOCKS5 NoAuth handshake and CONNECT with ATYP 0x03 (domain).
func socks5HandshakeDomain(t *testing.T, proxyAddr, targetHost string, targetPort uint16) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}

	// Greeting: VER=5, NMETHODS=1, METHOD=0 (NoAuth)
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		conn.Close()
		t.Fatalf("write greeting: %v", err)
	}
	methodResp := make([]byte, 2)
	if _, err := io.ReadFull(conn, methodResp); err != nil {
		conn.Close()
		t.Fatalf("read method reply: %v", err)
	}
	if methodResp[0] != 0x05 || methodResp[1] != 0x00 {
		conn.Close()
		t.Fatalf("unexpected method reply: %v", methodResp)
	}

	// CONNECT request with ATYP=0x03 (domain)
	req := make([]byte, 0, 7+len(targetHost))
	req = append(req, 0x05, 0x01, 0x00, 0x03, byte(len(targetHost)))
	req = append(req, targetHost...)
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], targetPort)
	req = append(req, portBytes[:]...)
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		t.Fatalf("write connect req: %v", err)
	}

	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		conn.Close()
		t.Fatalf("read connect reply header: %v", err)
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		conn.Close()
		t.Fatalf("connect failed, reply=%v", hdr)
	}
	switch hdr[3] {
	case 0x01: // IPv4 + port
		if _, err := io.ReadFull(conn, make([]byte, 6)); err != nil {
			conn.Close()
			t.Fatalf("read ipv4 bind addr: %v", err)
		}
	case 0x04: // IPv6 + port
		if _, err := io.ReadFull(conn, make([]byte, 18)); err != nil {
			conn.Close()
			t.Fatalf("read ipv6 bind addr: %v", err)
		}
	case 0x03:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			conn.Close()
			t.Fatalf("read domain len: %v", err)
		}
		if _, err := io.ReadFull(conn, make([]byte, int(lenBuf[0])+2)); err != nil {
			conn.Close()
			t.Fatalf("read domain bind addr: %v", err)
		}
	default:
		conn.Close()
		t.Fatalf("unexpected ATYP %d", hdr[3])
	}
	return conn
}

func TestMuxsocksEndToEndOverPipes(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	serverErrCh := make(chan error, 1)
	go func() {
		serverErrCh <- runServer(ServerConfig{
			In:     c2sR,
			Out:    s2cW,
			Logger: log.New(io.Discard, "", 0),
		})
	}()

	ymuxCfg := yamux.DefaultConfig()
	ymuxCfg.LogOutput = io.Discard
	clientRWC := newStdioRWC(s2cR, c2sW)
	session, err := yamux.Client(clientRWC, ymuxCfg)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sshDone := make(chan struct{})
	var sshWaitErr error
	clientErrCh := make(chan error, 1)
	go func() {
		clientErrCh <- serveClientSession(ctx, ln, session, sshDone, func() error { return sshWaitErr }, false, log.New(io.Discard, "", 0))
	}()

	proxyAddr := ln.Addr().String()

	// 1. Concurrent SOCKS5h HTTP requests over the single multiplexed session.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok:%s", r.URL.Query().Get("i"))
	}))
	defer httpSrv.Close()

	u, err := url.Parse(httpSrv.URL)
	if err != nil {
		t.Fatalf("parse httptest url: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi port: %v", err)
	}

	const workers = 10
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c := socks5HandshakeDomain(t, proxyAddr, "localhost", uint16(portNum))
			defer c.Close()

			req := fmt.Sprintf("GET /?i=%d HTTP/1.0\r\nHost: localhost\r\n\r\n", id)
			if _, err := io.WriteString(c, req); err != nil {
				t.Errorf("worker %d write: %v", id, err)
				return
			}
			body, err := io.ReadAll(c)
			if err != nil {
				t.Errorf("worker %d read: %v", id, err)
				return
			}
			want := fmt.Sprintf("ok:%d", id)
			if !bytes.Contains(body, []byte(want)) {
				t.Errorf("worker %d body %q does not contain %q", id, string(body), want)
			}
		}(i)
	}
	wg.Wait()

	// 2. Half-close test: target waits for client EOF before writing response.
	halfCloseLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen halfCloseLn: %v", err)
	}
	defer halfCloseLn.Close()
	go func() {
		conn, err := halfCloseLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		_, _ = conn.Write(append([]byte("echo:"), req...))
	}()

	hcPort := uint16(halfCloseLn.Addr().(*net.TCPAddr).Port)
	hcConn := socks5HandshakeDomain(t, proxyAddr, "localhost", hcPort)
	if _, err := io.WriteString(hcConn, "ping-half-close"); err != nil {
		t.Fatalf("write half-close payload: %v", err)
	}
	if err := hcConn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	hcResp, err := io.ReadAll(hcConn)
	hcConn.Close()
	if err != nil {
		t.Fatalf("read half-close response: %v", err)
	}
	if string(hcResp) != "echo:ping-half-close" {
		t.Fatalf("half-close response got %q, want %q", string(hcResp), "echo:ping-half-close")
	}

	// 3. Verify non-CONNECT command (BIND 0x02) is rejected.
	bindConn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial for bind check: %v", err)
	}
	_, _ = bindConn.Write([]byte{0x05, 0x01, 0x00})
	_, _ = io.ReadFull(bindConn, make([]byte, 2))
	_, _ = bindConn.Write([]byte{0x05, 0x02, 0x00, 0x01, 127, 0, 0, 1, 0x00, 0x50})
	bindResp := make([]byte, 4)
	if _, err := io.ReadFull(bindConn, bindResp); err != nil {
		bindConn.Close()
		t.Fatalf("read bind reply: %v", err)
	}
	bindConn.Close()
	if bindResp[1] == 0x00 {
		t.Fatalf("expected BIND command to be rejected, got success reply %v", bindResp)
	}

	// 4. Verify clean teardown with idle open stream when SSH exits non-zero.
	idleLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen idleLn: %v", err)
	}
	defer idleLn.Close()
	go func() {
		c, err := idleLn.Accept()
		if err == nil {
			defer c.Close()
			_, _ = io.Copy(io.Discard, c)
		}
	}()
	idleConn := socks5HandshakeDomain(t, proxyAddr, "localhost", uint16(idleLn.Addr().(*net.TCPAddr).Port))
	defer idleConn.Close()

	// Simulate SSH process dying with an exit error while idleConn is open.
	_ = clientRWC.Close()
	_ = s2cW.Close()
	sshWaitErr = errors.New("exit status 255")
	close(sshDone)

	select {
	case err := <-clientErrCh:
		if err == nil {
			t.Fatalf("expected non-nil error when SSH exits unexpectedly")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("client session did not tear down promptly with idle stream")
	}

	select {
	case err := <-serverErrCh:
		if err != nil {
			t.Fatalf("expected server clean exit on stdin EOF, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("server did not exit promptly after pipe close")
	}

	// Ensure idle local socket sees EOF promptly after teardown.
	_ = idleConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := bufio.NewReader(idleConn).Read(buf); err == nil {
		t.Fatalf("expected idleConn read error/EOF after teardown")
	}
}

func TestHelperServerProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MUXSOCKS_SERVER") != "1" {
		return
	}
	if err := runServer(ServerConfig{Logger: log.New(os.Stderr, "helper: ", log.LstdFlags)}); err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

func TestMuxsocksOverRealOSPipes(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServerProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_MUXSOCKS_SERVER=1")
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start helper: %v", err)
	}

	ymuxCfg := yamux.DefaultConfig()
	ymuxCfg.LogOutput = io.Discard
	rwc := newStdioRWC(stdoutPipe, stdinPipe)
	session, err := yamux.Client(rwc, ymuxCfg)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("yamux.Client: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	sshProc := startSSHProcess(cmd, rwc)
	clientErrCh := make(chan error, 1)
	go func() {
		clientErrCh <- serveClientSession(ctx, ln, session, sshProc.done, func() error { return sshProc.err }, false, log.New(io.Discard, "", 0))
	}()

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("real-os-pipe-ok"))
	}))
	defer httpSrv.Close()

	u, _ := url.Parse(httpSrv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	portNum, _ := strconv.Atoi(portStr)

	c := socks5HandshakeDomain(t, ln.Addr().String(), "localhost", uint16(portNum))
	_, _ = io.WriteString(c, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n")
	resp, err := io.ReadAll(c)
	c.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if !bytes.Contains(resp, []byte("real-os-pipe-ok")) {
		t.Fatalf("unexpected response: %q", string(resp))
	}

	cancel()
	_ = ln.Close()
	sshProc.terminate()
	_ = session.Close()

	select {
	case err := <-clientErrCh:
		if err != nil {
			t.Fatalf("expected clean exit on cancel, got %v (stderr: %s)", err, stderrBuf.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("client session did not exit on cancel")
	}
}

