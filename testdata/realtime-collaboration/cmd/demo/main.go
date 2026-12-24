package main

import (
	"log"
	"net/http"
	"time"

	"example.com/relayfile-collab/internal/backend"
)

func main() {
	mux := http.NewServeMux()
	mux.Handle("/api/status", backend.StatusHandler("relayfile-collab", "v1"))
	server := &http.Server{
		Addr:              ":8090",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	log.Fatal(server.ListenAndServe())
}
