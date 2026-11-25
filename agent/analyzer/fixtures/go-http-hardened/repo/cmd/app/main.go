package main

import (
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
)

var draining atomic.Bool

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", handleLivez)
	mux.HandleFunc("/readyz", handleReadyz)
	mux.HandleFunc("/version", handleVersion)
	srv := &http.Server{Addr: ":8080", Handler: mux}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		draining.Store(true)
		_ = srv.Close()
	}()
	log.Fatal(srv.ListenAndServe())
}

func handleLivez(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if draining.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func handleVersion(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(appID()))
}

func appID() string {
	if v, ok := os.LookupEnv("APP_CONFIG_FILE"); ok {
		return v
	}
	return "/run/config/app.yaml"
}

func dbPasswordFile() string {
	if v, ok := os.LookupEnv("DB_PASSWORD_FILE"); ok {
		return v
	}
	return "/run/secrets/db_app_password"
}
