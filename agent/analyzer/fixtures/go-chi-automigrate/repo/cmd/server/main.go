package main

import (
	"net/http"
	"os/signal"
	"syscall"

	"github.com/go-chi/chi/v5"
	"example.edu/todo/internal"
)

func main() {
	db := internal.MustOpenDB()
	_ = internal.MigrateSchema(db)

	r := chi.NewRouter()
	r.Get("/livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	r.Get("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	r.Get("/version", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	go func() {
		<-stop
		_ = http.DefaultServeMux
	}()
	_ = http.ListenAndServe(":8080", r)
}
