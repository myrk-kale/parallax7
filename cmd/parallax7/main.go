package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/myrk-kale/parallax7/internal/config"
	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/gateway"
)

const defaultPort = 7878

// listenAddress returns the loopback address for port. Port 0 lets the
// system choose a free port.
func listenAddress(port int) (string, error) {
	if port < 0 || port > 65535 {
		return "", fmt.Errorf("port must be between 0 and 65535")
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

func routeNames(t map[string]*url.URL) map[string]bool {
	names := make(map[string]bool, len(t))
	for name := range t {
		names[name] = true
	}
	return names
}

// writeReadyFile publishes the listening address atomically.
func writeReadyFile(path, address string) error {
	data, err := json.Marshal(map[string]any{"address": address, "url": "http://" + address, "pid": os.Getpid()})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".parallax7-ready-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func reportMetrics(logger *slog.Logger, settings *config.Settings, interval time.Duration, stopMetrics <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stopMetrics:
			return
		case <-ticker.C:
			for _, mod := range settings.Modules {
				m := mod.Metrics()
				logger.Info("metrics", "module", m.ID, "calls", m.Calls, "errors", m.Errors, "saturated", m.Saturated, "aborts", m.Aborts, "input_bytes", m.InputBytes, "output_bytes", m.OutputBytes, "in_flight", m.InFlight, "capacity", m.Capacity, "total_ns", m.TotalDuration.Nanoseconds(), "max_ns", m.MaxDuration.Nanoseconds())
			}
		}
	}
}

func run() error {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "server":
			if len(os.Args) < 3 || os.Args[2] != "logs" {
				return errors.New("usage: parallax7 server logs [--watch]")
			}
			return serverLogs(os.Args[3:])
		case "extensions", "ext":
			return extensionsCmd(os.Args[2:], os.Stdout)
		case "preset", "presets":
			return presetCmd(os.Args[2:], routeNames(gateway.DefaultTargets()), os.Stdout)
		}
	}
	return runWithTargets(gateway.DefaultTargets())
}

func runWithTargets(routes map[string]*url.URL) error {
	port := flag.Int("port", defaultPort, "local gateway port, 0 picks a free port")
	inspectCursor := flag.Bool("inspect-cursor", false, "enable the Cursor CLI endpoint with a required Wasm response policy")
	tunnel := flag.Bool("tunnel", false, "allow encrypted CONNECT tunnels to Grok and Cursor (no Wasm hooks)")
	configPath := flag.String("config", "", "JSON file that enables WebAssembly or built-in extensions")
	presetName := flag.String("preset", "", "named extension preset (built-in, user, or JSON path)")
	var extSpecs stringListFlag
	var extParams stringListFlag
	flag.Var(&extSpecs, "ext", "enable a built-in extension (repeatable, e.g. --ext secrets --ext compact:max_tokens=250000)")
	flag.Var(&extParams, "ext-param", "set a parameter on an enabled built-in extension (repeatable, e.g. --ext-param mock.status=429)")
	metrics := flag.Duration("metrics", 0, "interval for cumulative module metrics on stderr (0 disables)")
	wasmDebug := flag.Bool("wasm-debug", false, "forward rate-limited WebAssembly guest stderr")
	path := flag.String("log-file", logPath(), "JSON log path (- for stderr only)")
	var level slog.Level
	flag.TextVar(&level, "log-level", slog.LevelInfo, "minimum level: debug, info, warn, error")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: parallax7 [flags]\n       parallax7 server logs [--watch] [-n 20] [--json]\n       parallax7 extensions [name]\n       parallax7 preset <list|show|create|delete> [args]")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q, see parallax7 -help", flag.Arg(0))
	}
	logger, closeLog := newLogger(*path, level)
	defer closeLog()
	logger.Debug("logging enabled", "file", *path)
	if *metrics != 0 && *metrics < time.Second {
		return fmt.Errorf("metrics interval must be at least 1s or zero")
	}
	portSet := false
	flag.Visit(func(f *flag.Flag) { portSet = portSet || f.Name == "port" })

	if *inspectCursor {
		if *tunnel {
			return errors.New("--inspect-cursor cannot be combined with --tunnel")
		}
		routes["cursor"] = &url.URL{Scheme: "https", Host: "api2.cursor.sh"}
	}
	activations, presetPort, err := resolveActivations(*presetName, extSpecs, extParams)
	if err != nil {
		return err
	}
	var plan *extension.Plan
	readyFile := ""
	if *configPath != "" || len(activations) > 0 {
		// Guest output may include request content. Keep it out of the access file.
		guestLogger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
		validRoutes := routeNames(routes)
		loadOpts := config.Options{
			Logf:      func(format string, args ...any) { guestLogger.Info(fmt.Sprintf(format, args...)) },
			WasmDebug: *wasmDebug,
			Routes:    validRoutes,
			Builtins:  activations,
		}
		var settings *config.Settings
		if *configPath != "" {
			settings, err = config.Load(context.Background(), *configPath, validRoutes, loadOpts)
		} else {
			cwd, _ := os.Getwd()
			f := &config.File{Version: config.Version, Port: presetPort}
			settings, err = f.Build(context.Background(), cwd, loadOpts)
		}
		if err != nil {
			return err
		}
		plan, readyFile = settings.Plan, settings.ReadyFile
		defer plan.Close()
		if *metrics > 0 {
			stopMetrics := make(chan struct{})
			defer close(stopMetrics)
			go reportMetrics(logger, settings, *metrics, stopMetrics)
		}
		if !portSet {
			*port = settings.Port
		}
		if len(activations) > 0 {
			enabled := make([]string, 0, len(activations))
			for _, a := range activations {
				enabled = append(enabled, a.Name)
			}
			logger.Info("built-in extensions enabled", "extensions", enabled, "preset", *presetName)
		}
	}

	if *inspectCursor {
		if err := gateway.ValidateCursorPlan(plan); err != nil {
			return err
		}
	}
	address, err := listenAddress(*port)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}
	address = listener.Addr().String()

	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	handler := gateway.NewLogged(routes, plan, logger)
	if *tunnel {
		handler = gateway.WithTunnels(handler, logger)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return base },
	}
	if *inspectCursor {
		server.Protocols = new(http.Protocols)
		server.Protocols.SetHTTP1(true)
		server.Protocols.SetUnencryptedHTTP2(true)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown", "error", err)
		}
		// Upgraded connections are not tracked by Shutdown; cancelling the
		// base context closes them.
		cancelBase()
	}()

	if readyFile != "" {
		if err := writeReadyFile(readyFile, address); err != nil {
			listener.Close()
			return fmt.Errorf("write ready file: %w", err)
		}
		defer os.Remove(readyFile)
	}
	logger.Info("listening", "address", address)

	serveErr := server.Serve(listener)
	stop()
	<-shutdownDone
	if serveErr != nil && serveErr != http.ErrServerClosed {
		return fmt.Errorf("serve: %w", serveErr)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}
