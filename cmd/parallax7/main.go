package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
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

func targets() map[string]*url.URL {
	return map[string]*url.URL{
		"openai":    mustURL("https://api.openai.com"),
		"anthropic": mustURL("https://api.anthropic.com"),
		"chatgpt":   mustURL("https://chatgpt.com"),
		"gemini":    mustURL("https://generativelanguage.googleapis.com"),
		"opencode":  mustURL("https://opencode.ai"),
		"grok":      mustURL("https://cli-chat-proxy.grok.com"),
		"xai":       mustURL("https://api.x.ai"),
	}
}

func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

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

func run() error {
	port := flag.Int("port", defaultPort, "local gateway port, 0 picks a free port")
	configPath := flag.String("config", "", "JSON file that enables WebAssembly extensions")
	flag.Parse()
	portSet := false
	flag.Visit(func(f *flag.Flag) { portSet = portSet || f.Name == "port" })

	routes := targets()
	var plan *extension.Plan
	readyFile := ""
	if *configPath != "" {
		settings, err := config.Load(context.Background(), *configPath, routeNames(routes), config.Options{Logf: log.Printf})
		if err != nil {
			return err
		}
		plan, readyFile = settings.Plan, settings.ReadyFile
		defer plan.Close()
		if !portSet {
			*port = settings.Port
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
	server := &http.Server{
		Handler:           gateway.New(routes, plan),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return base },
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
			log.Printf("graceful shutdown: %v", err)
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
	log.Printf("parallax7 listening on http://%s", address)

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
		log.Fatal(err)
	}
}
