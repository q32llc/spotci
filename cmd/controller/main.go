package main

import (
	"context"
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
	server, err := platform.NewServer(context.Background(), cfg)
	if err != nil {
		log.Fatal(err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	httpServer := &http.Server{Addr: ":" + port, Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 110 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(httpServer.ListenAndServe())
}
