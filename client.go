package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
)

// ClientConfig configures the local SOCKS5-over-SSH client.
type ClientConfig struct {
	ListenAddr string
	SSHArgs    []string
	Verbose    bool
	Logger     *log.Logger
}

// buildSSHArgs prepends mandatory transport-safety flags so SSH runs
// binary-clean without PTY translation, escape interception, or config forwards.
func buildSSHArgs(userArgs []string) []string {
	prefix := []string{
		"-T",
		"-e", "none",
		"-o", "ClearAllForwardings=yes",
	}
	args := make([]string, 0, len(prefix)+len(userArgs))
	args = append(args, prefix...)
	args = append(args, userArgs...)
	return args
}

// runClient spawns the SSH subprocess, opens a yamux client session over its
// stdio pipes, and forwards local TCP connections to remote yamux streams.
func runClient(ctx context.Context, cfg ClientConfig) error {
	if len(cfg.SSHArgs) == 0 {
		return errors.New("missing ssh arguments; usage: muxsocks client [flags] -- <ssh-args...>")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "muxsocks client: ", log.LstdFlags)
	}

	sshArgs := buildSSHArgs(cfg.SSHArgs)
	cmd := exec.Command("ssh", sshArgs...)
	cmd.Stderr = os.Stderr

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("create ssh stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("create ssh stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ssh: %w", err)
	}

	if cfg.Verbose {
		logger.Printf("started ssh pid=%d args=%v", cmd.Process.Pid, sshArgs)
	}

	rwc := newStdioRWC(stdoutPipe, stdinPipe)
	sshProc := startSSHProcess(cmd, rwc)

	ymuxCfg := yamux.DefaultConfig()
	ymuxCfg.LogOutput = os.Stderr

	session, err := yamux.Client(rwc, ymuxCfg)
	if err != nil {
		sshProc.terminate()
		return fmt.Errorf("init yamux client: %w", err)
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		sshProc.terminate()
		_ = session.Close()
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}

	logger.Printf("listening on %s", ln.Addr().String())

	// If ctx is canceled (e.g. SIGINT/SIGTERM), terminate ssh so stdoutPipe
	// closes and session.Close() cannot block on a half-open SSH connection.
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
			sshProc.terminate()
			_ = session.Close()
		case <-stopWatch:
		}
	}()

	serveErr := serveClientSession(ctx, ln, session, sshProc.done, func() error { return sshProc.err }, cfg.Verbose, logger)
	close(stopWatch)

	// Ensure listener, ssh subprocess, and yamux session are torn down cleanly.
	_ = ln.Close()
	sshProc.terminate()
	_ = session.Close()
	return serveErr
}

// serveClientSession runs the TCP accept loop until ctx is canceled, the yamux
// session closes, or the SSH child process exits.
func serveClientSession(
	ctx context.Context,
	ln net.Listener,
	session *yamux.Session,
	sshDone <-chan struct{},
	sshErr func() error,
	verbose bool,
	logger *log.Logger,
) error {
	var wg sync.WaitGroup
	defer wg.Wait()

	acceptErrCh := make(chan error, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				acceptErrCh <- err
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				relayConn(c, session, verbose, logger)
			}(conn)
		}
	}()

	select {
	case <-ctx.Done():
		_ = ln.Close()
		_ = session.Close()
		return nil
	case <-session.CloseChan():
		_ = ln.Close()
		_ = session.Close()
		// Prefer reporting SSH exit error if SSH died simultaneously.
		select {
		case <-sshDone:
			if waitErr := sshErr(); waitErr != nil {
				return fmt.Errorf("ssh exited: %w", waitErr)
			}
			return errors.New("ssh exited unexpectedly")
		case <-time.After(100 * time.Millisecond):
			return errors.New("yamux session closed unexpectedly")
		}
	case <-sshDone:
		_ = ln.Close()
		_ = session.Close()
		if waitErr := sshErr(); waitErr != nil {
			return fmt.Errorf("ssh exited: %w", waitErr)
		}
		return errors.New("ssh exited unexpectedly")
	case err := <-acceptErrCh:
		_ = session.Close()
		return fmt.Errorf("accept local connection: %w", err)
	}
}

type closeWriter interface {
	CloseWrite() error
}

// relayConn opens a yamux stream for localConn and copies bytes in both
// directions, propagating half-close on clean EOF and aborting on error.
func relayConn(localConn net.Conn, session *yamux.Session, verbose bool, logger *log.Logger) {
	defer localConn.Close()

	stream, err := session.OpenStream()
	if err != nil {
		if verbose {
			logger.Printf("open yamux stream for %s failed: %v", localConn.RemoteAddr(), err)
		}
		return
	}
	defer stream.Close()

	if verbose {
		logger.Printf("opened stream %d for %s", stream.StreamID(), localConn.RemoteAddr())
	}

	relayDone := make(chan struct{})
	defer close(relayDone)
	go func() {
		select {
		case <-session.CloseChan():
			_ = localConn.SetDeadline(time.Now())
			_ = stream.SetDeadline(time.Now())
			_ = localConn.Close()
			_ = stream.Close()
		case <-relayDone:
		}
	}()

	errCh := make(chan error, 2)

	// localConn -> stream
	go func() {
		_, copyErr := io.Copy(stream, localConn)
		if copyErr == nil {
			_ = stream.Close()
		}
		errCh <- copyErr
	}()

	// stream -> localConn
	go func() {
		_, copyErr := io.Copy(localConn, stream)
		if copyErr == nil {
			if cw, ok := localConn.(closeWriter); ok {
				_ = cw.CloseWrite()
			}
		}
		errCh <- copyErr
	}()

	aborted := false
	for i := 0; i < 2; i++ {
		if copyErr := <-errCh; copyErr != nil && !aborted {
			aborted = true
			// Abort both sides immediately on first transport error so the
			// remaining copy goroutine cannot hang waiting on an idle peer.
			_ = localConn.SetDeadline(time.Now())
			_ = stream.SetDeadline(time.Now())
			_ = localConn.Close()
			_ = stream.Close()
		}
	}
}

type sshProcess struct {
	cmd  *exec.Cmd
	rwc  *stdioRWC
	done chan struct{}
	err  error
}

func startSSHProcess(cmd *exec.Cmd, rwc *stdioRWC) *sshProcess {
	p := &sshProcess{
		cmd:  cmd,
		rwc:  rwc,
		done: make(chan struct{}),
	}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p
}

func (p *sshProcess) terminate() {
	_ = p.rwc.Close()
	select {
	case <-p.done:
		return
	case <-time.After(300 * time.Millisecond):
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
}

// signalContext returns a context canceled on SIGINT or SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
