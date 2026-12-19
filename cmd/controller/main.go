package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/q32llc/spotci/internal/platform"
)

func main() {
	cfg, err := platform.ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	server, err := newServer(context.Background(), cfg)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.RuntimeDriver() == "aws" {
		if os.Getenv("AWS_LAMBDA_RUNTIME_API") == "" {
			log.Fatal("AWS runtime requires Lambda")
		}
		startLambda(cfg, server)
		return
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	httpServer := &http.Server{Addr: ":" + port, Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 110 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(httpServer.ListenAndServe())
}

func newServer(ctx context.Context, cfg platform.Config) (*platform.Server, error) {
	switch cfg.RuntimeDriver() {
	case "gcp":
		return newGCPServer(ctx, cfg)
	case "aws":
		return newAWSServer(ctx, cfg)
	default:
		return nil, fmt.Errorf("unknown runtime provider %q", cfg.RuntimeDriver())
	}
}
