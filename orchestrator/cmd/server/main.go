// Hafta 1 iskeleti: yalnız healthz. Slack/Socket Mode, SQLite store ve DB
// yürütücü sonraki haftalarda buraya bağlanacak (plan.md §2).
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/ozguragain/yuna/orchestrator/internal/config"
)

type healthResponse struct {
	Status string `json:"status"`
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(healthResponse{Status: "ok"})
	})

	srv := &http.Server{
		Addr:              cfg.Health.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("orchestrator healthz: http://%s/healthz", cfg.Health.Addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
