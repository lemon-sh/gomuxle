package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		printUsage(os.Stderr)
		os.Exit(2)
	}

	switch os.Args[1] {
	case "client":
		if err := runClientCmd(os.Args[2:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			fmt.Fprintf(os.Stderr, "muxsocks client error: %v\n", err)
			os.Exit(1)
		}
	case "server":
		if err := runServerCmd(os.Args[2:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			fmt.Fprintf(os.Stderr, "muxsocks server error: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		printUsage(os.Stderr)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", os.Args[1])
		printUsage(os.Stderr)
		os.Exit(2)
	}
}

func runClientCmd(args []string) error {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	listenAddr := fs.String("listen", "127.0.0.1:1080", "local TCP address to expose SOCKS5 proxy")
	verbose := fs.Bool("v", false, "enable verbose diagnostic logging to stderr")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: muxsocks client [-listen addr] [-v] -- <ssh-args...>\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return err
	}

	sshArgs := fs.Args()
	if len(sshArgs) == 0 {
		fs.Usage()
		return fmt.Errorf("ssh arguments required after --")
	}

	ctx, stop := signalContext()
	defer stop()

	return runClient(ctx, ClientConfig{
		ListenAddr: *listenAddr,
		SSHArgs:    sshArgs,
		Verbose:    *verbose,
		Logger:     log.New(os.Stderr, "muxsocks client: ", log.LstdFlags),
	})
}

func runServerCmd(args []string) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	verbose := fs.Bool("v", false, "enable verbose diagnostic logging to stderr")
	dialTimeout := fs.Duration("dial-timeout", defaultDialTimeout, "outbound TCP dial timeout")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: muxsocks server [-v] [-dial-timeout duration]\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dialTimeout <= 0 {
		*dialTimeout = 30 * time.Second
	}

	return runServer(ServerConfig{
		Verbose:     *verbose,
		DialTimeout: *dialTimeout,
		Logger:      log.New(os.Stderr, "muxsocks server: ", log.LstdFlags),
	})
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "muxsocks - multiplexed SOCKS5 over SSH stdio")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  muxsocks client [-listen 127.0.0.1:1080] [-v] -- <ssh-args...>")
	fmt.Fprintln(w, "  muxsocks server [-v] [-dial-timeout 30s]")
}
