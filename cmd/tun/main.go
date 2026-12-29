package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/Votchitsev/tun/internal/client"
	"golang.org/x/term"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func tokenPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "tun", "token"), nil
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tun login|run -port PORT [-host LOOPBACK]")
	}
	path, err := tokenPath()
	if err != nil {
		return err
	}
	switch args[0] {
	case "login":
		fmt.Fprint(os.Stderr, "Access token: ")
		var b []byte
		if term.IsTerminal(int(os.Stdin.Fd())) {
			b, err = term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
		} else {
			var line string
			line, err = bufio.NewReader(os.Stdin).ReadString('\n')
			b = []byte(line)
		}
		if err != nil {
			return err
		}
		token := strings.TrimSpace(string(b))
		if token == "" {
			return errors.New("empty access token")
		}
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".token-*")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(tmp.Name()) }()
		if err = tmp.Chmod(0600); err != nil {
			_ = tmp.Close()
			return err
		}
		if _, err = tmp.WriteString(token + "\n"); err != nil {
			_ = tmp.Close()
			return err
		}
		if err = tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), path)
	case "run":
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		port := fs.String("port", "", "local port")
		host := fs.String("host", "127.0.0.1", "local loopback address")
		serverURL := fs.String("server", "https://control.tun.votchitsev.dev", "server origin")
		if err = fs.Parse(args[1:]); err != nil {
			return err
		}
		if *port == "" {
			return errors.New("-port is required")
		}
		target := net.JoinHostPort(*host, *port)
		if err = client.ValidateTarget(target); err != nil {
			return err
		}
		if _, err = client.NormalizeServerURL(*serverURL); err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("access token missing; run tun login: %w", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return client.Run(ctx, client.Config{ServerURL: *serverURL, Token: strings.TrimSpace(string(b)), LocalAddress: target, OnURL: func(u string) { fmt.Println(u) }})
	}
	return errors.New("unknown command")
}
