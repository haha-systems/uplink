package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const usage = `Usage: uplink [--config FILE] COMMAND

Commands:
  init
  serve [--transport http|stdio]
  project add ALIAS ROOT [DESCRIPTION]
  project remove ALIAS
  project list
  doctor
  version
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "uplink:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("uplink", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	configPath := flags.String("config", "", "Local TOML configuration")
	flags.Usage = func() { fmt.Fprint(diagnostics, usage) }
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}

		return err
	}

	args = flags.Args()
	if len(args) == 0 {
		flags.Usage()
		return errors.New("missing command")
	}

	if args[0] == "version" && len(args) == 1 {
		fmt.Fprintln(out, version)
		return nil
	}

	if *configPath == "" {
		path, err := defaultConfigPath()
		if err != nil {
			return err
		}

		*configPath = path
	}

	name, err := filepath.Abs(*configPath)
	if err != nil {
		return err
	}

	switch args[0] {
	case "init":
		if len(args) != 1 {
			return errors.New("usage: uplink init")
		}

		if err := writeConfig(name, defaults(), true); err != nil {
			return err
		}

		fmt.Fprintln(out, name)
		return nil

	case "project":
		return projectCommand(name, args[1:], out)
	case "serve":
		return serveCommand(ctx, name, args[1:], out, diagnostics)
	case "doctor":
		if len(args) == 1 {
			return doctor(name, out)
		}
	}

	flags.Usage()
	return errors.New("invalid command or arguments")
}

func projectCommand(name string, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "list" {
		c, err := loadConfig(name)
		if err != nil {
			return err
		}

		for _, alias := range slices.Sorted(maps.Keys(c.Projects)) {
			p := c.Projects[alias]
			fmt.Fprintf(out, "%s\t%s\t%s\n", alias, p.Root, p.Description)
		}

		return nil
	}

	if len(args) < 2 || (args[0] != "add" && args[0] != "remove") {
		return errors.New("usage: uplink project add ALIAS ROOT [DESCRIPTION] | remove ALIAS | list")
	}

	lock, err := lockConfig(name)
	if err != nil {
		return err
	}
	defer lock.Close()
	c, err := loadConfig(name)
	if err != nil {
		return err
	}

	alias := args[1]
	switch args[0] {
	case "add":
		if len(args) < 3 || len(args) > 4 {
			return errors.New("usage: uplink project add ALIAS ROOT [DESCRIPTION]")
		}

		if _, exists := c.Projects[alias]; exists {
			return errors.New("project alias already exists")
		}

		root, err := filepath.Abs(args[2])
		if err != nil {
			return err
		}

		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}

		spec := projectConfig{Root: root}
		if len(args) == 4 {
			spec.Description = args[3]
		}

		c.Projects[alias] = spec
		if err := c.validate(); err != nil {
			return err
		}

		file, err := openProjectRoot(root)
		if err != nil {
			return err
		}

		_ = file.Close()

	case "remove":
		if len(args) != 2 {
			return errors.New("usage: uplink project remove ALIAS")
		}

		if _, exists := c.Projects[alias]; !exists {
			return errors.New("project alias does not exist")
		}

		delete(c.Projects, alias)
	}

	return writeConfig(name, c, false)
}

func doctor(name string, out io.Writer) error {
	path, err := localPath(name)
	if err != nil {
		return err
	}

	name = path
	c, err := loadConfig(name)
	if err != nil {
		return err
	}

	s, err := newService(c, name)
	if err != nil {
		return err
	}
	defer s.close()
	fmt.Fprintf(out, "Config OK · %d authorised projects · %s\n", len(c.Projects), c.Transport)
	if c.Transport == "http" {
		fmt.Fprintf(out, "MCP endpoint http://%s/mcp\n", c.Listen)
		if s.httpAuth.enabled {
			fmt.Fprintln(out, "HTTP bearer authentication enabled")
		} else {
			fmt.Fprintln(out, noHTTPAuthWarning)
		}
	}

	fmt.Fprintln(out, "Native Go search")

	fmt.Fprintf(out, "Audit logging enabled: %t\n", c.Audit)
	return nil
}

func serveCommand(ctx context.Context, name string, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	transport := flags.String("transport", "", "Override the configured transport")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}

		return err
	}

	if flags.NArg() != 0 {
		return errors.New("unexpected serve arguments")
	}

	name, err := localPath(name)
	if err != nil {
		return err
	}

	c, err := loadCanonicalConfig(name)
	if err != nil {
		return err
	}

	if *transport != "" {
		c.Transport = *transport
		if err := c.validate(); err != nil {
			return err
		}
	}

	s, err := newService(c, name)
	if err != nil {
		return err
	}
	defer s.close()
	s.diagnostics = diagnostics
	logOut := out
	if c.Transport == "stdio" {
		logOut = diagnostics
	}

	s.logger = newRequestLogger(logOut)
	watchCtx, stopWatch := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		s.watch(watchCtx, *transport)
	}()
	defer func() {
		stopWatch()
		<-watchDone
	}()
	if c.Transport == "stdio" {
		err := s.server().Run(ctx, &mcp.StdioTransport{})
		if errors.Is(err, context.Canceled) {
			return nil
		}

		return err
	}

	return serveHTTP(ctx, s)
}

func serveHTTP(ctx context.Context, s *service) error {
	s.mu.Lock()
	c := s.current.config
	s.mu.Unlock()
	address := c.Listen
	host, port, _ := net.SplitHostPort(address)
	if host == "localhost" {
		address = net.JoinHostPort("127.0.0.1", port)
	}

	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	timeout := time.Duration(c.TimeoutSeconds) * time.Second
	server := &http.Server{
		Handler: s.httpHandler(address), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 125 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	if !s.httpAuth.enabled {
		s.logger.Warn(noHTTPAuthWarning)
	}

	authMode := "open"
	if s.httpAuth.enabled {
		authMode = "bearer"
	}

	s.logger.Info("ready ♡", "url", "http://"+address+"/mcp", "projects", len(c.Projects), "auth", authMode)
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		s.logger.Info("bye ♡")
		return nil
	}

	return err
}
