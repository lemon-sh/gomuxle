package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/things-go/go-socks5"
)

const defaultDialTimeout = 30 * time.Second

// ServerConfig configures the remote SOCKS5-over-yamux server.
type ServerConfig struct {
	Verbose     bool
	DialTimeout time.Duration
	Logger      *log.Logger
	In          io.Reader
	Out         io.WriteCloser
}

// runServer runs the yamux server over stdio (or configured streams) and
// dispatches accepted streams to the SOCKS5 engine.
func runServer(cfg ServerConfig) error {
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "muxsocks server: ", log.LstdFlags)
	}
	in := cfg.In
	if in == nil {
		in = os.Stdin
	}
	out := cfg.Out
	if out == nil {
		out = os.Stdout
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}

	socksOpts := []socks5.Option{
		socks5.WithAuthMethods([]socks5.Authenticator{&socks5.NoAuthAuthenticator{}}),
		socks5.WithRule(&socks5.PermitCommand{EnableConnect: true}),
		socks5.WithResolver(socks5.DNSResolver{}),
		socks5.WithDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, network, addr)
		}),
	}
	if cfg.Verbose {
		socksOpts = append(socksOpts, socks5.WithLogger(socks5.NewLogger(logger)))
	}
	socksSrv := socks5.NewServer(socksOpts...)

	ymuxCfg := yamux.DefaultConfig()
	ymuxCfg.LogOutput = os.Stderr

	rwc := newStdioRWC(in, out)
	session, err := yamux.Server(rwc, ymuxCfg)
	if err != nil {
		return fmt.Errorf("init yamux server: %w", err)
	}
	defer session.Close()

	if cfg.Verbose {
		logger.Printf("yamux server started (dial timeout %s)", dialTimeout)
	}

	for {
		stream, err := session.AcceptStream()
		if err != nil {
			if errors.Is(err, yamux.ErrSessionShutdown) || errors.Is(err, io.EOF) {
				if cfg.Verbose {
					logger.Printf("yamux session closed: %v", err)
				}
				return nil
			}
			return fmt.Errorf("accept yamux stream: %w", err)
		}

		go func(st *yamux.Stream) {
			defer st.Close()
			if cfg.Verbose {
				logger.Printf("accepted stream %d", st.StreamID())
			}
			if err := socksSrv.ServeConn(halfCloseStream{Stream: st}); err != nil && cfg.Verbose {
				logger.Printf("stream %d closed with error: %v", st.StreamID(), err)
			}
		}(stream)
	}
}
