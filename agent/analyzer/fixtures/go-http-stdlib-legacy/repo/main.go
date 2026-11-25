package main

import (
	"log"
	"net/http"
)

func homePage(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("students"))
}

func listStudents(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`[{"id": 1}]`))
}

func main() {
	http.HandleFunc("/", homePage)
	http.HandleFunc("/api/students", listStudents)
	log.Fatal(http.ListenAndServe(":8091", nil))
}
