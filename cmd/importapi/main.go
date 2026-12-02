// Command importapi serves POST /imports with the bulk member import handler.
//
//	go run .
//	curl -X POST --data-binary @members.csv 'http://localhost:8080/imports?batch=B1'
package main

import (
	"log"
	"net/http"
	"time"

	importapi "bulk-import-api"
)

func main() {
	store := importapi.NewMemoryStore()
	handler := importapi.NewImporter(store, func() time.Time { return time.Now() })

	mux := http.NewServeMux()
	mux.Handle("/imports", handler)

	addr := ":8080"
	log.Printf("listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
