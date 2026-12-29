package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Votchitsev/tun/internal/server"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tun-server serve|token create|token revoke")
	}
	switch args[0] {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		listen := fs.String("listen", "127.0.0.1:17890", "loopback listener")
		zone := fs.String("zone", "tun.votchitsev.dev", "public DNS zone")
		path := fs.String("tokens", "/var/lib/tun/tokens.json", "token store")
		maxSessions := fs.Int("max-sessions", 128, "active session limit")
		maxRequests := fs.Int("max-requests", 64, "server request limit")
		maxTunnelRequests := fs.Int("max-tunnel-requests", 16, "per tunnel request limit")
		dataTimeout := fs.Duration("data-timeout", 10*time.Second, "data connection deadline")
		requestTimeout := fs.Duration("request-timeout", 2*time.Minute, "whole request deadline")
		idleTimeout := fs.Duration("idle-timeout", time.Minute, "data inactivity deadline")
		maxBody := fs.Int64("max-body", 10<<20, "request and response body limit")
		maxHeaders := fs.Int64("max-headers", 32<<10, "request and response header limit")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *maxSessions < 1 || *maxRequests < 1 || *maxTunnelRequests < 1 || *dataTimeout <= 0 || *requestTimeout <= 0 || *idleTimeout <= 0 || *maxBody < 1 || *maxHeaders < 1 || *maxHeaders > 1<<30 {
			return errors.New("server limits must be positive and header limit at most 1 GiB")
		}
		host, _, err := net.SplitHostPort(*listen)
		if err != nil {
			return err
		}
		if host != "127.0.0.1" && host != "::1" {
			return errors.New("listener must use a loopback address")
		}
		tokens, err := server.OpenTokens(*path)
		if err != nil {
			return err
		}
		h := server.New(server.Config{Tokens: tokens, Zone: *zone, MaxSessions: *maxSessions, MaxRequests: *maxRequests, MaxRequestsPerTunnel: *maxTunnelRequests, DataTimeout: *dataTimeout, RequestTimeout: *requestTimeout, IdleTimeout: *idleTimeout, MaxBody: *maxBody, MaxHeaders: *maxHeaders})
		srv := &http.Server{Addr: *listen, Handler: h, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: int(*maxHeaders)}
		return srv.ListenAndServe()
	case "token":
		if len(args) < 2 {
			return errors.New("usage: tun-server token create|revoke")
		}
		fs := flag.NewFlagSet("token", flag.ContinueOnError)
		path := fs.String("tokens", "/var/lib/tun/tokens.json", "token store")
		name := fs.String("name", "", "token label")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		tokens, err := server.OpenTokens(*path)
		if err != nil {
			return err
		}
		switch args[1] {
		case "create":
			token, id, err := tokens.Create(*name)
			if err != nil {
				return err
			}
			fmt.Printf("id: %s\ntoken: %s\n", id, token)
			return nil
		case "revoke":
			if fs.NArg() != 1 {
				return errors.New("token ID required")
			}
			return tokens.Revoke(fs.Arg(0))
		}
	}
	return errors.New("unknown command")
}
