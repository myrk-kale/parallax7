package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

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

func listenAddress(port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("port must be between 1 and 65535")
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

func run() error {
	port := flag.Int("port", defaultPort, "local gateway port")
	flag.Parse()

	address, err := listenAddress(*port)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}

	server := &http.Server{
		Handler:           gateway.New(targets()),
		ReadHeaderTimeout: 10 * time.Second,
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
	}()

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
